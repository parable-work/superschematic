// The form and record models of fixture-ui-api, its resources, and React's
// components over them, run in bun: TestTheGoldenPackageTypeChecksAndRenders copies
// this file into the generated package as ui.test.tsx and runs it there,
// beside the package's SDK and types package and React.
import { describe, expect, test } from 'bun:test';
import { renderToStaticMarkup } from 'react-dom/server';
// react-test-renderer runs effects, which a static render skips.
// @ts-expect-error: the test's React host brings it, untyped.
import { act, create } from 'react-test-renderer';
import { FixtureUiApiSDK, ApiError } from '@schemas/fixture-ui-api-sdk';
import { FixtureUiApiLive } from '@schemas/fixture-ui-api-sdk/live';
import {
  OrderInputForm,
  OrderRecord,
  ProductRecord,
  AvatarInputForm,
  orderCancelOrderOperation,
  orderPlaceOrderOperation,
  productListProductsChoices,
  profileUploadAvatarOperation,
  operations,
  callerPermissions,
  identity,
  accountLoginOperation,
  adminListUsersOperation,
  resources,
  ticketCreateTicketOperation,
  ticketDeleteTicketOperation,
  ticketListTicketsOperation,
  ticketBehaviorsRollupsViewOperation,
  ticketResource,
  ticketUpdateTicketOperation,
  ticketWatchTicketOperation,
} from './models';
import {
  allows,
  consentInput,
  isRoleProposal,
  decimalToMinor,
  errorsOf,
  itemState,
  identityFailure,
  listValue,
  liveLoad,
  needsForm,
  newListState,
  nextPage,
  pageOf,
  previousPage,
  refine,
  sortBy,
  sortOf,
  mayTake,
  minorToDecimal,
  newOperationState,
  newState,
  readOperation,
  readText,
  showValue,
  stateOf,
  validateState,
  writeText,
} from './runtime';
import type { FormState } from './runtime';
import {
  Account,
  ConfirmEmail,
  Form,
  NewUser,
  OAuthConsent,
  OperationForm,
  RecordTable,
  RecordView,
  ResourceCreate,
  ResourceDetail,
  ResourceEdit,
  ResourceList,
  RoleForm,
  RoleProposals,
  Roles,
  SignIn,
  SignOut,
  SignUp,
  UIProvider,
  UserDetail,
  Users,
} from './react';

/** A client of the SDK whose requests the fake answers, and the requests it heard. */
function clientOf(answer: (url: URL, init: RequestInit) => { status: number; body: unknown }) {
  const requests: { method: string; url: URL; body: unknown }[] = [];
  const sdk = new FixtureUiApiSDK({
    baseUrl: 'http://shop.test',
    fetch: async (input, init = {}) => {
      const url = new URL(String(input instanceof Request ? input.url : input));
      const body = typeof init.body === 'string' ? JSON.parse(init.body) : init.body;
      requests.push({ method: init.method ?? 'GET', url, body });
      const { status, body: answerBody } = answer(url, init);
      // A success is the API's envelope; a failure, a problem document.
      const wire = status < 300 ? { data: answerBody, meta: { requestId: 'req-1' } } : answerBody;
      return new Response(JSON.stringify(wire), { status, headers: { 'Content-Type': 'application/json' } });
    },
  });
  return { sdk, requests };
}

const product = (id: string, name: string) => ({ id, name, sku: `SKU-${name}`, price: 1250, inStock: true });
const PRODUCT_A = '0b6d3f1e-6a3b-4bd5-8f53-61c6b8f4a001';
const PRODUCT_B = '0b6d3f1e-6a3b-4bd5-8f53-61c6b8f4a002';
const ORDER_ID = '0b6d3f1e-6a3b-4bd5-8f53-61c6b8f4a0ff';

const order = {
  id: ORDER_ID,
  customerName: 'Ada Lovelace',
  status: 'shipped',
  total: 4250,
  currency: 'EUR',
  placedAt: '2026-03-04T05:06:07Z',
  lines: [{ productId: PRODUCT_A, quantity: 2 }],
  shipping: { line1: '1 Analytical Way', city: 'London' },
};

describe('reading a control', () => {
  test('each read', () => {
    expect(readText({ read: 'integer' }, '12')).toEqual({ ok: true, value: 12 });
    expect(readText({ read: 'integer' }, '1.5')).toEqual({ ok: false, message: 'must be a whole number' });
    expect(readText({ read: 'number' }, '1.5')).toEqual({ ok: true, value: 1.5 });
    expect(readText({ read: 'text' }, '')).toEqual({ ok: true, value: undefined });
    expect(readText({ read: 'boolean' }, true)).toEqual({ ok: true, value: true });
    expect(readText({ read: 'json_text' }, '{"a":1}')).toEqual({ ok: true, value: { a: 1 } });
    expect(readText({ read: 'json_text' }, '{')).toEqual({ ok: false, message: 'must be JSON' });
    expect(readText({ read: 'date_time' }, '2026-03-04T05:06')).toEqual({ ok: true, value: '2026-03-04T05:06:00.000Z' });
    expect(readText({ read: 'minor_amount' }, '12.00')).toEqual({ ok: false, message: 'must be a whole number of minor units' });
    expect(writeText({ read: 'date_time' }, '2026-03-04T05:06:07Z')).toBe('2026-03-04T05:06');
  });

  test('money in its currency', () => {
    expect(minorToDecimal(2500, 'GBP')).toBe('25.00');
    expect(minorToDecimal(-5, 'GBP')).toBe('-0.05');
    expect(minorToDecimal(2500, 'JPY')).toBe('2500');
    expect(decimalToMinor('12.5', 'GBP', false)).toBe(1250);
    expect(decimalToMinor('12.345', 'GBP', false)).toBe('GBP has 2 decimals at most');
    expect(decimalToMinor('-1', 'GBP', false)).toBe('must not be negative');
    expect(decimalToMinor('-1', 'GBP', true)).toBe(-100);
    expect(decimalToMinor('1.5', 'JPY', false)).toBe('JPY has no decimals');
    expect(readText({ read: 'money', currency: 'GBP', signed: false }, '7.25')).toEqual({ ok: true, value: 725 });
  });
});

describe('a form of OrderInput', () => {
  test('a new form holds each default and the rows a list starts with', () => {
    const state = newState(OrderInputForm);
    expect(state.speed).toBe('standard');
    expect(state.tip).toBe('5.00');
    expect(state.giftWrap).toBe(false);
    expect(Array.isArray(state.lines) && state.lines.length).toBe(1);
    expect(state.giftTags).toEqual([]);
    expect(state.extras).toEqual([]);
  });

  test('a blank form has the validator’s errors at their paths, and the controls’ own', () => {
    const state = newState(OrderInputForm);
    const lines = state.lines as FormState[];
    const read = validateState(OrderInputForm, { ...state, lines: [{ ...lines[0], quantity: 'two' }] });
    expect(Object.keys(read.errors).sort()).toEqual(['customerName', 'email', 'lines[0].productId', 'lines[0].quantity']);
    expect(read.errors['lines[0].quantity']?.[0]?.message).toBe('must be a whole number');
  });

  test('a filled form reads as the input’s JSON, an empty optional object left out', () => {
    const state: FormState = {
      ...newState(OrderInputForm),
      email: 'ada@example.com',
      customerName: 'Ada',
      lines: [{ productId: PRODUCT_A, quantity: '2' }],
      extras: ['insurance'],
      giftTags: ['blue'],
      deliverAfter: '2026-03-04T05:06',
      metadata: '{"source":"web"}',
    };
    const read = validateState(OrderInputForm, state);
    expect(read.errors).toEqual({});
    expect(read.value).toEqual({
      email: 'ada@example.com',
      customerName: 'Ada',
      lines: [{ productId: PRODUCT_A, quantity: 2 }],
      deliverAfter: '2026-03-04T05:06:00.000Z',
      extras: ['insurance'],
      speed: 'standard',
      tip: 500,
      giftTags: ['blue'],
      giftWrap: false,
      metadata: { source: 'web' },
    });
    const shipped = validateState(OrderInputForm, { ...state, shipping: { line1: '1 Way', city: '', postcode: 'n1' } });
    expect(Object.keys(shipped.errors).sort()).toEqual(['shipping.city', 'shipping.postcode']);
  });

  test('a value written into a form reads back as itself', () => {
    const value = {
      email: 'ada@example.com',
      customerName: 'Ada',
      lines: [{ productId: PRODUCT_A, quantity: 3 }],
      tip: 125,
      speed: 'express',
      giftWrap: true,
    };
    expect(validateState(OrderInputForm, stateOf(OrderInputForm, value)).value).toEqual({ ...value, giftTags: [] });
  });
});

describe('an operation’s form', () => {
  test('its arguments, a required one missing, and its call', async () => {
    const missing = readOperation(orderCancelOrderOperation, newOperationState(orderCancelOrderOperation));
    expect(Object.keys(missing.errors).sort()).toEqual(['orderId', 'reason']);

    const { sdk, requests } = clientOf(() => ({ status: 200, body: { ...order, status: 'cancelled' } }));
    const read = readOperation(orderCancelOrderOperation, { orderId: ORDER_ID, reason: 'Too late' });
    expect(read.errors).toEqual({});
    const result = await orderCancelOrderOperation.submit(sdk, read.value);
    expect(result.status).toBe('cancelled');
    expect(requests[0]?.method).toBe('POST');
    expect(requests[0]?.url.pathname).toBe(`/api/orders/${ORDER_ID}/cancel`);
    expect(requests[0]?.body).toEqual({ reason: 'Too late' });
  });

  test('a 400’s errors land at their paths', async () => {
    const { sdk } = clientOf(() => ({ status: 400, body: { code: 'invalid', message: 'invalid', errors: { 'lines[0].productId': [{ validator: 'exists', message: 'no such product' }] } } }));
    const state = { ...newOperationState(orderPlaceOrderOperation), email: 'ada@example.com', customerName: 'Ada', lines: [{ productId: PRODUCT_B, quantity: '1' }] };
    const read = readOperation(orderPlaceOrderOperation, state);
    expect(read.errors).toEqual({});
    let caught: unknown;
    try {
      await orderPlaceOrderOperation.submit(sdk, read.value);
    } catch (error) {
      caught = error;
    }
    expect(caught).toBeInstanceOf(ApiError);
    expect(errorsOf(caught)).toEqual({ 'lines[0].productId': [{ validator: 'exists', message: 'no such product' }] });
  });

  test('an upload sends its file as a part of its own', async () => {
    const { sdk, requests } = clientOf(() => ({ status: 200, body: { id: ORDER_ID, caption: 'Me' } }));
    const missing = readOperation(profileUploadAvatarOperation, newOperationState(profileUploadAvatarOperation));
    expect(missing.errors.image?.[0]?.message).toBe('required field');
    const file = new File(['png'], 'me.png', { type: 'image/png' });
    const read = readOperation(profileUploadAvatarOperation, { image: file, caption: 'Me' });
    expect(read.errors).toEqual({});
    expect(read.value.input).toEqual({ caption: 'Me' });
    await profileUploadAvatarOperation.submit(sdk, read.value);
    const form = requests[0]?.body as FormData;
    expect(form.get('data')).toBe('{"caption":"Me"}');
    expect((form.get('image') as File).name).toBe('me.png');
  });

  test('an action shows only to a caller who holds its permissions', () => {
    // As the servers decide it: any one permission the route names is
    // enough, and a permission covers the ones nested under it.
    expect(orderCancelOrderOperation.permissions).toEqual(['orders.write', 'orders.cancel']);
    expect(mayTake(orderCancelOrderOperation, ['orders.read'])).toBe(false);
    expect(mayTake(orderCancelOrderOperation, ['orders.write'])).toBe(true);
    expect(mayTake(orderCancelOrderOperation, new Set(['orders.cancel']))).toBe(true);
    expect(mayTake(orderCancelOrderOperation, ['orders'])).toBe(true);
    expect(mayTake(orderCancelOrderOperation, ['order', 'orders.write.all', 'orders.', ''])).toBe(false);
    expect(mayTake(orderCancelOrderOperation, [])).toBe(false);
    expect(mayTake(orderCancelOrderOperation, undefined)).toBe(false);
    expect(mayTake(profileUploadAvatarOperation, undefined)).toBe(true);
    expect(Object.keys(operations).sort()).toEqual([
      'account.approveOAuthRequest',
      'account.capabilities',
      'account.changePassword',
      'account.confirmEmail',
      'account.createApiKey',
      'account.denyOAuthRequest',
      'account.getOAuthRequest',
      'account.listApiKeys',
      'account.listOAuthGrants',
      'account.listSessions',
      'account.login',
      'account.logout',
      'account.me',
      'account.register',
      'account.revokeApiKey',
      'account.revokeOAuthGrant',
      'account.revokeSession',
      'account.rotateApiKey',
      'account.sendEmailConfirmation',
      'admin.approveRoleProposal',
      'admin.approveUser',
      'admin.createRole',
      'admin.createUser',
      'admin.deleteRole',
      'admin.denyRoleProposal',
      'admin.disableUser',
      'admin.enableUser',
      'admin.getUser',
      'admin.grantRole',
      'admin.listRoleProposals',
      'admin.listRoles',
      'admin.listUserApiKeys',
      'admin.listUserOAuthGrants',
      'admin.listUsers',
      'admin.revokeRole',
      'admin.revokeUserApiKey',
      'admin.revokeUserOAuthGrant',
      'admin.setUserPassword',
      'admin.updateRole',
      'order.cancelOrder',
      'order.placeOrder',
      'product.getProduct',
      'product.listProducts',
      'profile.uploadAvatar',
      'ticket-behaviors.rollups.view',
      'ticket.createTicket',
      'ticket.deleteTicket',
      'ticket.getTicket',
      'ticket.listTickets',
      'ticket.unwatchTicket',
      'ticket.updateTicket',
      'ticket.watchTicket',
    ]);
  });
});

describe('choices from RefersTo', () => {
  test('the options operation lists, searches and looks up the items', async () => {
    const { sdk, requests } = clientOf(url => ({
      status: 200,
      body: { items: [product(PRODUCT_A, 'Anvil'), product(PRODUCT_B, 'Bellows')].filter(p => !url.searchParams.get('ids') || url.searchParams.get('ids')!.includes(p.id)), next: null },
    }));
    expect(await productListProductsChoices.list(sdk, 'an')).toEqual([
      { value: PRODUCT_A, label: 'Anvil' },
      { value: PRODUCT_B, label: 'Bellows' },
    ]);
    expect(requests[0]?.url.searchParams.get('q')).toBe('an');
    expect(requests[0]?.url.searchParams.get('limit')).toBe('5');
    expect(await productListProductsChoices.lookup!(sdk, [PRODUCT_B])).toEqual([{ value: PRODUCT_B, label: 'Bellows' }]);
    expect(requests[1]?.url.searchParams.get('ids')).toBe(PRODUCT_B);
  });
});

describe('a record', () => {
  test('each value shows by its shape', () => {
    const shape = (name: string) => OrderRecord.fields.find(field => field.name === name)!.shape;
    expect(showValue(shape('status'), 'shipped')).toBe('Shipped');
    expect(showValue(shape('total'), 4250, order)).toBe('€42.50');
    expect(showValue(shape('placedAt'), order.placedAt)).toBe('2026-03-04 05:06 UTC');
    expect(showValue(shape('shipping'), order.shipping)).toBe('Address');
    expect(showValue(ProductRecord.fields.find(field => field.name === 'price')!.shape, 1250)).toBe('£12.50');
    expect(showValue(ProductRecord.fields.find(field => field.name === 'inStock')!.shape, true)).toBe('Yes');
    expect(OrderRecord.fields.some(field => field.name === 'note')).toBe(false);
  });
});

describe("React's components", () => {
  test('a form renders each field, its errors at their paths, and no hidden field', () => {
    const state = newState(OrderInputForm);
    const html = renderToStaticMarkup(
      <UIProvider choices={{ customerName: [{ value: 'Ada', label: 'Ada Lovelace' }] }}>
        <Form
          model={OrderInputForm}
          state={state}
          onChange={() => undefined}
          errors={{ email: [{ validator: 'required', message: 'required field' }], 'lines[0].quantity': [{ validator: 'min', message: 'must be at least 1' }] }}
        />
      </UIProvider>
    );
    expect(html).toContain('type="email"');
    expect(html).toContain('Where the receipt goes.');
    expect(html).toContain('<legend>Line 1</legend>');
    expect(html).toContain('Add a line');
    expect(html).toContain('Tip (GBP)');
    expect(html).toContain('value="5.00"');
    expect(html).toContain('Deliver after (UTC)');
    expect(html).toContain('type="datetime-local"');
    expect(html).toContain('<option value="express">Express</option>');
    expect(html).toContain('<option value="Ada">Ada Lovelace</option>');
    expect(html).toContain('Gift wrap');
    expect(html).toContain('<li>required field</li>');
    expect(html).toContain('<li>must be at least 1</li>');
    expect(html).toContain('data-path="lines[0].quantity"');
    expect(html).toContain('<textarea');
    expect(html).not.toContain('Channel');
    // A reference is a select whose choices load through the client.
    expect(html).toContain('aria-label="Find a product"');
  });

  test('an upload’s form has a file input that takes its media types', () => {
    const html = renderToStaticMarkup(<Form model={AvatarInputForm} state={newState(AvatarInputForm)} onChange={() => undefined} />);
    expect(html).toContain('type="file"');
    expect(html).toContain('accept="image/png,image/jpeg"');
  });

  test("an operation's form has its arguments and a submit", () => {
    const { sdk } = clientOf(() => ({ status: 200, body: order }));
    const html = renderToStaticMarkup(<OperationForm op={orderCancelOrderOperation} client={sdk} />);
    expect(html).toContain('Order id');
    expect(html).toContain('Reason');
    expect(html).toContain('<button type="submit" class="sf-submit">Cancel order</button>');
  });

  test('a record shows each field, and a list of objects as a table', () => {
    const html = renderToStaticMarkup(<RecordView model={OrderRecord} value={order} heading />);
    expect(html).toContain('<h2 class="sf-title">Ada Lovelace</h2>');
    expect(html).toContain('<dt>Customer</dt>');
    expect(html).toContain('Shipped');
    expect(html).toContain('€42.50');
    expect(html).toContain('<time dateTime="2026-03-04T05:06:07Z">2026-03-04 05:06 UTC</time>');
    expect(html).toContain('<th scope="col">Product</th>');
    expect(html).toContain('1 Analytical Way');
    expect(html).not.toContain('Note');
  });

  test("a table shows a column per summary field", () => {
    const html = renderToStaticMarkup(<RecordTable model={ProductRecord} rows={[product(PRODUCT_A, 'Anvil')]} />);
    expect(html).toContain('<th scope="col">Name</th><th scope="col">SKU</th><th scope="col">Price</th>');
    expect(html).toContain('£12.50');
    expect(renderToStaticMarkup(<RecordTable model={ProductRecord} rows={[]} />)).toContain('No product yet.');
  });
});

const TICKET_A = '0b6d3f1e-6a3b-4bd5-8f53-61c6b8f4a0a1';
const TICKET_B = '0b6d3f1e-6a3b-4bd5-8f53-61c6b8f4a0a2';
const ticket = (id: string, title: string, priority: number, open = true) => ({ id, title, priority, open, watcherIds: [] });
const tickets = { items: [ticket(TICKET_A, 'Printer jam', 2), ticket(TICKET_B, 'No coffee', 5, false)], next: 'c2' };
const list = ticketResource.list!;

describe('a resource over table operations', () => {
  test('its list, detail, forms and actions are the table operations’', () => {
    expect(resources.Ticket).toBe(ticketResource);
    expect(ticketResource.noun).toBe('Ticket');
    expect(ticketResource.key).toBe('id');
    expect(list.operation).toBe(ticketListTicketsOperation);
    expect(list.page).toEqual({ defaultLimit: 2, maxLimit: 10 });
    expect(list.sort).toEqual({ param: 'sort', fields: ['title', 'priority'], default: 'title' });
    expect(list.search).toBe('q');
    expect(list.filter?.fields.map(field => [field.name, field.kind])).toEqual([
      ['priority', 'int'],
      ['open', 'bool'],
      ['title', 'string'],
      ['productId', 'uuid'],
    ]);
    expect(ticketResource.create).toBe(ticketCreateTicketOperation);
    expect(ticketResource.update).toBe(ticketUpdateTicketOperation);
    expect(ticketResource.actions.map(action => [action.operation.operation, action.kind, action.scope])).toEqual([
      ['ticket.deleteTicket', 'delete', 'item'],
      ['ticket.watchTicket', 'add', 'item'],
      ['ticket.unwatchTicket', 'remove', 'item'],
    ]);
    expect(ticketResource.permissions).toBe(callerPermissions);
  });

  test('a list sends its search, sort, filters and page through the SDK', async () => {
    const { sdk, requests } = clientOf(() => ({ status: 200, body: tickets }));
    let state = refine(newListState(), {
      search: ' jam ',
      filters: { priority: { operator: 'gte', value: '2' }, open: { operator: 'eq', value: 'true' }, title: { operator: 'in', value: 'Printer jam, No coffee' } },
    });
    state = sortBy(list, state, 'priority');
    state = nextPage({ ...state, limit: 50 }, 'c2');
    const read = listValue(list, state);
    expect(read.errors).toEqual({});
    expect(read.value.args).toEqual({ q: 'jam' });
    const page = pageOf(await list.operation.submit(sdk, read.value));
    expect(page).toEqual(tickets);
    const url = requests[0]!.url;
    expect(url.pathname).toBe('/api/tickets');
    expect(url.searchParams.get('q')).toBe('jam');
    expect(url.searchParams.get('sort')).toBe('priority');
    expect(url.searchParams.get('limit')).toBe('10');
    expect(url.searchParams.get('cursor')).toBe('c2');
    expect(url.searchParams.get('filter[priority][gte]')).toBe('2');
    expect(url.searchParams.get('filter[open]')).toBe('true');
    expect(url.searchParams.get('filter[title][in]')).toBe('Printer jam,No coffee');
  });

  test('a filter its field cannot read is an error at its path, and a blank one is left out', () => {
    const read = listValue(list, refine(newListState(), { filters: { priority: { operator: 'eq', value: 'high' }, title: { operator: 'contains', value: ' ' } } }));
    expect(read.errors).toEqual({ 'filter.priority': [{ validator: 'type', message: 'must be a whole number' }] });
    expect(read.value.query).toEqual({});
  });

  test('a sort turns on a second click, and pages go back the way they came', () => {
    const first = newListState();
    expect(sortOf(list, first)).toEqual({ field: 'title', descending: false });
    expect(sortOf(list, sortBy(list, first, 'title'))).toEqual({ field: 'title', descending: true });
    expect(sortOf(list, sortBy(list, sortBy(list, first, 'title'), 'title'))).toEqual({ field: 'title', descending: false });
    const second = nextPage(first, 'c2');
    const third = nextPage(second, 'c3');
    expect(third.cursor).toBe('c3');
    expect(previousPage(third)).toEqual(second);
    expect(previousPage(second).cursor).toBeUndefined();
    expect(refine(third, { search: 'x' }).cursor).toBeUndefined();
    expect(pageOf([1, 2])).toEqual({ items: [1, 2], next: null });
  });

  test('an edit starts from the item, and sends its key in the path', async () => {
    const { sdk, requests } = clientOf(() => ({ status: 200, body: ticket(TICKET_A, 'Printer fixed', 1) }));
    const state = itemState(ticketUpdateTicketOperation, tickets.items[0]);
    expect(state).toEqual({ id: TICKET_A, title: 'Printer jam', priority: '2', open: true });
    const read = readOperation(ticketUpdateTicketOperation, { ...state, title: 'Printer fixed', priority: '1' });
    expect(read.errors).toEqual({});
    await ticketUpdateTicketOperation.submit(sdk, read.value);
    expect(requests[0]?.method).toBe('PATCH');
    expect(requests[0]?.url.pathname).toBe(`/api/tickets/${TICKET_A}`);
    expect(requests[0]?.body).toEqual({ title: 'Printer fixed', priority: 1, open: true });
  });

  test('an action that takes no more than the key is a button, and the caller’s permissions decide who sees it', async () => {
    expect(needsForm(ticketDeleteTicketOperation, ['id'])).toBe(false);
    expect(needsForm(ticketWatchTicketOperation, [])).toBe(true);
    expect(needsForm(ticketCreateTicketOperation, [])).toBe(true);
    expect(allows({ status: 'unknown' }, ticketDeleteTicketOperation)).toBe(true);
    expect(allows({ status: 'loading' }, ticketDeleteTicketOperation)).toBe(false);
    expect(allows({ status: 'held', permissions: new Set(['tickets.read']) }, ticketDeleteTicketOperation)).toBe(false);
    expect(allows({ status: 'held', permissions: new Set(['tickets.delete']) }, ticketDeleteTicketOperation)).toBe(true);

    const { sdk, requests } = clientOf(() => ({
      status: 200,
      body: { user: { id: TICKET_A, login: 'ada@example.com', name: 'Ada' }, roles: [], permissions: ['tickets.read', 'tickets.delete'] },
    }));
    expect(await callerPermissions.load(sdk)).toEqual(['tickets.read', 'tickets.delete']);
    expect(requests[0]?.url.pathname).toBe('/api/auth/me');
  });
});

describe("React's resource views", () => {
  const readers = ['tickets.read'];
  const writers = ['tickets.read', 'tickets.write', 'tickets.delete'];

  test('a list has its search, filters, sortable columns, rows, actions and pager', () => {
    const html = renderToStaticMarkup(
      <UIProvider permissions={writers}>
        <ResourceList resource={ticketResource} initialPage={tickets} onCreate={() => undefined} onSelect={() => undefined} />
      </UIProvider>
    );
    expect(html).toContain('aria-label="Search ticket"');
    expect(html).toContain('<legend>Priority</legend>');
    expect(html).toContain('<option value="gte">is at least</option>');
    expect(html).toContain('<option value="contains">contains</option>');
    expect(html).toContain('<option value="true">Yes</option>');
    expect(html).toContain('aria-sort="ascending"><button type="button" class="sf-sort">Title</button>');
    expect(html).toContain('<button type="button" class="sf-sort">Priority</button>');
    expect(html).toContain('<button type="button" class="sf-select">Printer jam</button>');
    expect(html).toContain('No coffee');
    expect(html).toContain('New ticket');
    expect(html).toContain('<th scope="col">Actions</th>');
    expect(html).toContain('>Delete ticket</button>');
    expect(html).toContain('>Watch ticket</button>');
    expect(html).toContain('<button type="button" class="sf-previous" disabled="">Previous</button>');
    expect(html).toContain('<button type="button" class="sf-next">Next</button>');
  });

  test('a list shows a caller only the actions they may take', () => {
    const reader = renderToStaticMarkup(
      <UIProvider permissions={readers}>
        <ResourceList resource={ticketResource} initialPage={tickets} onCreate={() => undefined} />
      </UIProvider>
    );
    expect(reader).not.toContain('New ticket');
    expect(reader).not.toContain('Delete ticket');
    expect(reader).toContain('Watch ticket');
    const nobody = renderToStaticMarkup(
      <UIProvider permissions={[]}>
        <ResourceList resource={ticketResource} initialPage={{ items: [], next: null }} onCreate={() => undefined} />
      </UIProvider>
    );
    expect(nobody).not.toContain('Actions');
    expect(nobody).toContain('No ticket yet.');
    expect(nobody).toContain('<button type="button" class="sf-next" disabled="">Next</button>');
    // With no permissions given and a client to ask GET auth/me, nothing
    // a permission guards shows while they load.
    const { sdk } = clientOf(() => ({ status: 200, body: tickets }));
    const loading = renderToStaticMarkup(<ResourceList resource={ticketResource} client={sdk} initialPage={tickets} onCreate={() => undefined} />);
    expect(loading).not.toContain('New ticket');
    expect(loading).not.toContain('Watch ticket');
  });

  test('a detail shows the item, an Edit button and its actions', () => {
    const html = renderToStaticMarkup(
      <UIProvider permissions={writers}>
        <ResourceDetail resource={ticketResource} item={tickets.items[0]} onEdit={() => undefined} />
      </UIProvider>
    );
    expect(html).toContain('<h2 class="sf-title">Printer jam</h2>');
    expect(html).toContain('<dt>Priority</dt>');
    expect(html).toContain('<button type="button" class="sf-edit">Edit</button>');
    expect(html).toContain('>Delete ticket</button>');
    const reader = renderToStaticMarkup(
      <UIProvider permissions={readers}>
        <ResourceDetail resource={ticketResource} item={tickets.items[0]} onEdit={() => undefined} />
      </UIProvider>
    );
    expect(reader).not.toContain('Edit');
  });

  test('the create and edit forms', () => {
    const { sdk } = clientOf(() => ({ status: 200, body: tickets.items[0] }));
    const create = renderToStaticMarkup(
      <UIProvider permissions={writers}>
        <ResourceCreate resource={ticketResource} client={sdk} />
      </UIProvider>
    );
    expect(create).toContain('Title');
    expect(create).toContain('type="checkbox"');
    expect(create).toContain('<button type="submit" class="sf-submit">Create ticket</button>');
    const edit = renderToStaticMarkup(
      <UIProvider permissions={writers}>
        <ResourceEdit resource={ticketResource} client={sdk} item={tickets.items[0]} />
      </UIProvider>
    );
    expect(edit).toContain('value="Printer jam"');
    expect(edit).toContain('value="2"');
    expect(edit).not.toContain('>Id<');
    expect(edit).toContain('<button type="submit" class="sf-submit">Save</button>');
    const reader = renderToStaticMarkup(
      <UIProvider permissions={readers}>
        <ResourceCreate resource={ticketResource} client={sdk} />
        <ResourceEdit resource={ticketResource} client={sdk} item={tickets.items[0]} />
      </UIProvider>
    );
    expect(reader).toBe('');
  });
});

(globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;
// react-test-renderer is deprecated in React 19 and says so once, and React
// notes that it renders UIProvider beside the static renderer above; it
// still renders, and the hooks need nothing of a DOM.
const quiet = console.error;
console.error = (...args: unknown[]) => {
  if (typeof args[0] === 'string' && (args[0].includes('react-test-renderer is deprecated') || args[0].includes('multiple renderers concurrently'))) return;
  quiet(...args);
};

/** A stream of a subscribe method, which the test pushes results into. */
function stream(options: { signal?: AbortSignal }) {
  const queue: unknown[] = [];
  let wake: (() => void) | undefined;
  const handle = {
    closed: false,
    push(value: unknown) {
      queue.push(value);
      wake?.();
    },
    iterable: undefined as unknown as AsyncIterable<unknown>,
  };
  options.signal?.addEventListener('abort', () => {
    handle.closed = true;
    wake?.();
  });
  handle.iterable = (async function* () {
    while (!handle.closed) {
      if (queue.length === 0) {
        await new Promise<void>(resolve => (wake = resolve));
        wake = undefined;
        continue;
      }
      yield queue.shift();
    }
  })();
  return handle;
}

/**
 * A live client over a fake SDK, whose ticket list's subscribe method
 * opens a stream the test pushes pages into, and whose list method fails:
 * a list read through the live client calls it never. Its product list is
 * empty.
 */
function liveOf() {
  const streams: { params: unknown; push(value: unknown): void; closed: boolean }[] = [];
  const sdk = {
    ticket: {
      subscribeListTickets(params: unknown, options: { signal?: AbortSignal }) {
        const s = stream(options);
        streams.push({ params, push: s.push, get closed() { return s.closed; } });
        return s.iterable;
      },
      listTickets() {
        throw new Error('a live list refetched');
      },
    },
    // The product filter's choices.
    product: {
      listProducts: async () => ({ items: [], next: null }),
    },
  };
  return { live: new FixtureUiApiLive(sdk as unknown as FixtureUiApiSDK), sdk: sdk as unknown as FixtureUiApiSDK, streams };
}

/** Lets the streams' pushes reach the store and React. */
async function settle() {
  await act(async () => {
    await new Promise(resolve => setTimeout(resolve, 5));
  });
}

describe('a list that stays current', () => {
  test('a @subscribable list reads through the live client, with its search, sort, filter and page', () => {
    const { live, streams } = liveOf();
    const state = nextPage(sortBy(list, refine(newListState(), { search: 'jam', filters: { priority: { operator: 'gte', value: '2' } } }), 'priority'), 'c2');
    const query = list.live!(live, listValue(list, state).value);
    const stop = query.subscribe(() => undefined);
    expect(streams[0]?.params).toEqual({ sort: 'priority', cursor: 'c2', filter: { priority: { gte: 2 } }, q: 'jam' });
    stop();
    expect(ticketResource.list?.live).toBeDefined();
  });

  test('a live read’s state is a list’s load', () => {
    const before = { items: [], next: null };
    expect(liveLoad({ status: 'loading' }, before)).toEqual({ status: 'loading', page: before });
    expect(liveLoad({ status: 'success', data: tickets })).toEqual({ status: 'success', page: tickets });
    const failed = new ApiError('invalid', 400, undefined, { q: [{ validator: 'maxLength', message: 'too long' }] });
    expect(liveLoad({ status: 'error', error: failed }, before).status).toBe('invalid');
    expect(liveLoad({ status: 'error', error: new Error('down') }, before)).toEqual({ status: 'error', error: new Error('down'), page: before });
  });

  test('a list view shows each page the server sends, with no refetch', async () => {
    const { live, sdk, streams } = liveOf();
    let view: { toJSON(): unknown; unmount(): void } | undefined;
    await act(async () => {
      view = create(
        <UIProvider client={sdk} live={live} permissions={['tickets.read']}>
          <ResourceList resource={ticketResource} />
        </UIProvider>
      );
    });
    const text = () => JSON.stringify(view!.toJSON());
    expect(streams.length).toBe(1);
    expect(text()).toContain('Loading…');
    streams[0]!.push(tickets);
    await settle();
    expect(text()).toContain('Printer jam');
    expect(text()).toContain('No coffee');
    // A ticket changes: the server sends the page again, and the view
    // shows it, over the one stream.
    streams[0]!.push({ items: [ticket(TICKET_A, 'Printer fixed', 2)], next: null });
    await settle();
    expect(text()).toContain('Printer fixed');
    expect(text()).not.toContain('No coffee');
    expect(streams.length).toBe(1);
    await act(async () => view!.unmount());
  });
});

/** A client whose fake answers the ticket list and the product list, and the requests it heard. */
function shopClient() {
  return clientOf(url =>
    url.pathname === '/api/products'
      ? { status: 200, body: { items: [product(PRODUCT_A, 'Anvil'), product(PRODUCT_B, 'Bellows')], next: null } }
      : { status: 200, body: tickets }
  );
}

/** The host elements of a rendered tree a test finds by type and props. */
function hosts(view: { root: { findAll(match: (node: { type: unknown; props: Record<string, unknown> }) => boolean): { props: Record<string, any> }[] } }, type: string, props: Record<string, unknown>) {
  return view.root.findAll(node => node.type === type && Object.entries(props).every(([key, value]) => node.props[key] === value));
}

describe('a list a reader types into', () => {
  test('the search box waits for the reader to stop typing, and Enter sends it at once', async () => {
    const { sdk, requests } = shopClient();
    let view: any;
    await act(async () => {
      view = create(
        <UIProvider client={sdk} permissions={['tickets.read']} typingDelay={30}>
          <ResourceList resource={ticketResource} />
        </UIProvider>
      );
    });
    await settle();
    const lists = () => requests.filter(request => request.url.pathname === '/api/tickets');
    expect(lists().length).toBe(1);
    const search = () => hosts(view, 'input', { 'aria-label': 'Search ticket' })[0]!;
    for (const text of ['j', 'ja', 'jam']) {
      await act(async () => search().props.onChange({ target: { value: text } }));
    }
    expect(lists().length).toBe(1);
    await act(async () => {
      await new Promise(resolve => setTimeout(resolve, 60));
    });
    await settle();
    expect(lists().length).toBe(2);
    expect(lists()[1]!.url.searchParams.get('q')).toBe('jam');
    await act(async () => search().props.onChange({ target: { value: 'jams' } }));
    await act(async () => search().props.onKeyDown({ key: 'Enter', currentTarget: { value: 'jams' } }));
    await settle();
    expect(lists().length).toBe(3);
    expect(lists()[2]!.url.searchParams.get('q')).toBe('jams');
    await act(async () => view.unmount());
  });

  test('a filter by a reference offers the items of its list, and sends the one chosen', async () => {
    const productFilter = list.filter!.fields.find(field => field.name === 'productId')!;
    expect(productFilter.choices).toBe(productListProductsChoices);
    const { sdk, requests } = shopClient();
    let view: any;
    await act(async () => {
      view = create(
        <UIProvider client={sdk} permissions={['tickets.read']} typingDelay={10}>
          <ResourceList resource={ticketResource} />
        </UIProvider>
      );
    });
    await settle();
    const select = () => hosts(view, 'select', { name: 'productId' })[0]!;
    expect(select().findAll((node: any) => node.type === 'option').map((option: any) => option.children.join(''))).toEqual(['—', 'Anvil', 'Bellows']);
    expect(hosts(view, 'input', { 'aria-label': 'Find a product' }).length).toBe(1);
    await act(async () => select().props.onChange({ target: { value: PRODUCT_B } }));
    await settle();
    const last = requests.filter(request => request.url.pathname === '/api/tickets').at(-1)!;
    expect(last.url.searchParams.get('filter[productId]')).toBe(PRODUCT_B);
    // Is one of: a checkbox per item, the one chosen still checked.
    const operator = hosts(view, 'select', { 'aria-label': 'Product: how to compare' })[0]!;
    await act(async () => operator.props.onChange({ target: { value: 'in' } }));
    const boxes = () => hosts(view, 'input', { type: 'checkbox' }).filter((box: any) => box.props.value === PRODUCT_A || box.props.value === PRODUCT_B);
    expect(boxes().map((box: any) => [box.props.value, box.props.checked])).toEqual([
      [PRODUCT_A, false],
      [PRODUCT_B, true],
    ]);
    await act(async () => boxes()[0]!.props.onChange({ target: { checked: true } }));
    await settle();
    const both = requests.filter(request => request.url.pathname === '/api/tickets').at(-1)!;
    expect(both.url.searchParams.get('filter[productId][in]')).toBe(`${PRODUCT_B},${PRODUCT_A}`);
    await act(async () => view.unmount());
  });
});

const ADA = '0b6d3f1e-6a3b-4bd5-8f53-61c6b8f4b001';
const BOB = '0b6d3f1e-6a3b-4bd5-8f53-61c6b8f4b002';
const ADMIN_ROLE = '0b6d3f1e-6a3b-4bd5-8f53-61c6b8f4c001';
const CLERK_ROLE = '0b6d3f1e-6a3b-4bd5-8f53-61c6b8f4c002';
const KEY = '0b6d3f1e-6a3b-4bd5-8f53-61c6b8f4d001';
const admin = { id: ADMIN_ROLE, name: 'Admin', permissions: ['identity.users.read', 'identity.users.write', 'identity.roles.read', 'identity.roles.write'] };
const clerk = { id: CLERK_ROLE, name: 'Clerk', permissions: ['tickets.read'] };
const ada = { id: ADA, login: 'ada@example.com', name: 'Ada', disabled: false, pending: false, roles: [{ id: ADMIN_ROLE, name: 'Admin' }] };
const bob = { id: BOB, login: 'bob@example.com', name: 'Bob', disabled: false, pending: true, roles: [] };
const created = '2026-03-04T05:06:07Z';
const GRANT = '0b6d3f1e-6a3b-4bd5-8f53-61c6b8f4e001';
const PROPOSAL = '0b6d3f1e-6a3b-4bd5-8f53-61c6b8f4f001';
const oauthClient = { id: 'https://tool.test/client.json', name: 'Ticket Tool', redirectHost: 'tool.test', loopbackOnly: false, kind: 'metadataDocument' };
const oauthRequest = {
  id: GRANT,
  client: oauthClient,
  permissions: ['tickets.read', 'tickets.delete'],
  held: ['tickets.read'],
  offlineAccess: true,
  resource: 'https://shop.test/mcp',
  expiresAt: created,
  nonce: 'n1',
};
const proposal = { id: PROPOSAL, kind: 'grant', status: 'pending', roleId: CLERK_ROLE, userId: BOB, proposedBy: BOB, proposedAt: created };

/**
 * A client of the user model's routes: the fake answers each by its method
 * and path, from answers, else as the identity runtime would for Ada, an
 * administrator; every request is heard.
 */
function identityClient(answers: { [route: string]: { status: number; body: unknown } } = {}) {
  return clientOf((url, init) => {
    const route = `${init.method ?? 'GET'} ${url.pathname}`;
    if (answers[route] !== undefined) return answers[route]!;
    switch (route) {
      case 'GET /api/auth/me':
        return { status: 200, body: { user: { id: ADA, login: ada.login, name: ada.name }, roles: [{ id: ADMIN_ROLE, name: 'Admin' }], permissions: admin.permissions } };
      case 'GET /api/auth/sessions':
        return { status: 200, body: [{ id: 's1', createdAt: created, expiresAt: created, current: true }, { id: 's2', createdAt: created, expiresAt: created, current: false }] };
      case 'GET /api/auth/keys':
        return { status: 200, body: [{ id: KEY, name: 'CI', tokenHint: 'abcd', createdAt: created, expiresAt: created }] };
      case 'POST /api/auth/keys':
        return { status: 200, body: { id: KEY, name: 'Deploy', token: 'sk_live_once', createdAt: created, expiresAt: created } };
      case 'GET /api/auth/admin/users':
        return { status: 200, body: url.searchParams.get('pending') === 'true' ? [bob] : [ada, bob] };
      case 'GET /api/auth/admin/roles':
        return { status: 200, body: [admin, clerk] };
      case `PUT /api/auth/admin/users/${BOB}/roles/${CLERK_ROLE}`:
        return { status: 200, body: { ...bob, roles: [{ id: CLERK_ROLE, name: 'Clerk' }] } };
      case `POST /api/auth/admin/users/${BOB}/approve`:
        return { status: 200, body: { ...bob, pending: false } };
      case `GET /api/auth/admin/users/${BOB}/keys`:
        return { status: 200, body: [] };
      case 'GET /api/auth/oauth/grants':
        return { status: 200, body: [{ id: GRANT, client: oauthClient, permissions: ['tickets.read'], createdAt: created, expiresAt: created }] };
      case `GET /api/auth/admin/users/${BOB}/oauth/grants`:
        return { status: 200, body: [] };
      case `GET /api/auth/oauth/requests/${GRANT}`:
        return { status: 200, body: oauthRequest };
      case `POST /api/auth/oauth/requests/${GRANT}/approve`:
        return { status: 200, body: { redirectTo: 'https://tool.test/back?code=c1&state=s1' } };
      case `POST /api/auth/oauth/requests/${GRANT}/deny`:
        return { status: 200, body: { redirectTo: 'https://tool.test/back?error=access_denied&state=s1' } };
      case 'GET /api/auth/admin/role-proposals':
        return { status: 200, body: url.searchParams.get('status') === 'approved' ? [] : [proposal] };
      case `POST /api/auth/admin/role-proposals/${PROPOSAL}/approve`:
        return { status: 200, body: { ...proposal, status: 'approved', decidedBy: ADA, decidedAt: created } };
      default:
        return { status: 200, body: true };
    }
  });
}

/** Renders element under react-test-renderer, its effects run. */
async function mount(element: unknown) {
  let view: any;
  await act(async () => {
    view = create(element);
  });
  await settle();
  return view;
}

/** The text a rendered tree shows. */
function textOf(view: any): string {
  return JSON.stringify(view.toJSON());
}

/** Types value into the input named name, and submits its form. */
async function fill(view: any, values: { [name: string]: string }) {
  for (const [name, value] of Object.entries(values)) {
    await act(async () => hosts(view, 'input', { name })[0]!.props.onChange({ target: { value } }));
  }
}

async function submit(view: any) {
  await act(async () => view.root.findAll((node: any) => node.type === 'form')[0]!.props.onSubmit({ preventDefault() {} }));
  await settle();
}

async function click(view: any, label: string) {
  const button = view.root.findAll((node: any) => node.type === 'button' && node.children.join('') === label)[0];
  if (button === undefined) throw new Error(`no button ${label} in ${textOf(view)}`);
  await act(async () => button.props.onClick());
  await settle();
}

describe('the identity model', () => {
  test('each of the user model’s operations the API serves, by what it does', () => {
    expect(identity.login).toBe(accountLoginOperation);
    expect(identity.listUsers).toBe(adminListUsersOperation);
    expect(identity.permissions).toBe(callerPermissions);
    expect(Object.keys(identity)).toContain('revokeUserApiKey');
    expect(Object.keys(identity)).not.toContain('capabilities');
  });

  test('a failure is told as the reader can act on it', () => {
    expect(identityFailure(new ApiError('unauthorized', 401, { code: 'invalid_credentials' }))).toBe('The login or the password is wrong.');
    expect(identityFailure(new ApiError('unauthorized', 401, { code: 'invalid_credentials' }), true)).toBe('The current password is wrong.');
    expect(identityFailure(new ApiError('forbidden', 403, { code: 'pending_approval' }))).toBe('Your account waits for an administrator to approve it.');
    expect(identityFailure(new ApiError('slow down', 429, { code: 'rate_limited' }))).toBe('Too many tries. Wait a minute, then try again.');
    expect(identityFailure(new Error('down'))).toBeUndefined();
  });
});

describe('sign-in, sign-up and sign-out', () => {
  test('sign-in asks for a login and a password, and keeps a cookie session', async () => {
    const html = renderToStaticMarkup(<SignIn identity={identity} />);
    expect(html).toContain('<h2 class="sf-title">Sign in</h2>');
    expect(html).toContain('type="email"');
    expect(html).toContain('type="password"');
    expect(html).not.toContain('Session');
    const { sdk, requests } = identityClient({ 'POST /api/auth/login': { status: 200, body: { user: { id: ADA, login: ada.login, name: 'Ada' }, expiresAt: created } } });
    let signedIn: unknown;
    const view = await mount(<SignIn identity={identity} client={sdk} onDone={result => (signedIn = result)} />);
    await fill(view, { login: 'ada@example.com', password: 'correct horse' });
    await submit(view);
    expect(requests[0]?.url.pathname).toBe('/api/auth/login');
    expect(requests[0]?.body).toEqual({ login: 'ada@example.com', password: 'correct horse', session: 'cookie' });
    expect((signedIn as { user: { name: string } }).user.name).toBe('Ada');
  });

  test('a wrong password, and an account that waits for approval, each say so', async () => {
    for (const [status, code, said] of [
      [401, 'invalid_credentials', 'The login or the password is wrong.'],
      [403, 'pending_approval', 'Your account waits for an administrator to approve it.'],
    ] as const) {
      const { sdk } = identityClient({ 'POST /api/auth/login': { status, body: { code, message: code } } });
      const view = await mount(<SignIn identity={identity} client={sdk} />);
      await fill(view, { login: 'bob@example.com', password: 'correct horse' });
      await submit(view);
      expect(textOf(view)).toContain(said);
    }
  });

  test('sign-up registers, and sign-out ends the session', async () => {
    expect(renderToStaticMarkup(<SignUp identity={identity} />)).toContain('<button type="submit" class="sf-submit">Sign up</button>');
    expect(renderToStaticMarkup(<SignUp identity={{ ...identity, register: undefined }} />)).toBe('');
    const { sdk, requests } = identityClient();
    let out = false;
    const view = await mount(<SignOut identity={identity} client={sdk} onDone={() => (out = true)} />);
    await click(view, 'Sign out');
    expect(requests[0]?.method).toBe('POST');
    expect(requests[0]?.url.pathname).toBe('/api/auth/logout');
    expect(out).toBe(true);
  });
});

describe('the account page', () => {
  test('shows the caller, changes their password, and lists their sessions and keys', async () => {
    const { sdk, requests } = identityClient();
    const view = await mount(<Account identity={identity} client={sdk} />);
    const text = textOf(view);
    expect(text).toContain('ada@example.com');
    expect(text).toContain('Admin');
    expect(text).toContain('Current password');
    expect(text).toContain('New password');
    expect(text).toContain('Changing your password signs you out of every other session.');
    expect(text).toContain('Active sessions');
    expect(text).toContain('Revoke current session');
    expect(text).toContain('API keys');
    expect(text).toContain('abcd');
    await fill(view, { current: 'old password', password: 'new password' });
    await submit(view);
    const change = requests.find(request => request.url.pathname === '/api/auth/password')!;
    expect(change.body).toEqual({ current: 'old password', password: 'new password' });
    expect(textOf(view)).toContain('Your password is changed.');
  });

  test('a new key’s token shows once', async () => {
    const { sdk, requests } = identityClient();
    const view = await mount(<Account identity={{ ...identity, changePassword: undefined }} client={sdk} />);
    await fill(view, { name: 'Deploy' });
    await submit(view);
    expect(requests.find(request => request.method === 'POST' && request.url.pathname === '/api/auth/keys')?.body).toEqual({ name: 'Deploy' });
    expect(textOf(view)).toContain('sk_live_once');
    expect(textOf(view)).toContain('Copy it now: it is not shown again.');
  });
});

describe('the users and roles pages', () => {
  const administrator = admin.permissions;

  test('the users show only to a caller who may read them, and filter to the ones who wait', async () => {
    expect(renderToStaticMarkup(<UIProvider permissions={['tickets.read']}><Users identity={identity} /></UIProvider>)).toBe('');
    const { sdk, requests } = identityClient();
    const view = await mount(
      <UIProvider client={sdk} permissions={administrator}>
        <Users identity={identity} onCreate={() => undefined} onSelect={() => undefined} />
      </UIProvider>
    );
    expect(textOf(view)).toContain('Pending approval');
    expect(textOf(view)).toContain('New user');
    expect(hosts(view, 'button', { className: 'sf-select' }).length).toBe(2);
    await act(async () => hosts(view, 'input', { type: 'checkbox' })[0]!.props.onChange({ target: { checked: true } }));
    await settle();
    expect(requests.at(-1)?.url.searchParams.get('pending')).toBe('true');
    expect(hosts(view, 'button', { className: 'sf-select' }).length).toBe(1);
    const reader = renderToStaticMarkup(<UIProvider permissions={['identity.users.read']}><NewUser identity={identity} /></UIProvider>);
    expect(reader).toBe('');
  });

  test('an administrator of firstUser’s permissions, identity alone, sees both pages and their New buttons', async () => {
    const { sdk } = identityClient();
    const view = await mount(
      <UIProvider client={sdk} permissions={['identity']}>
        <Users identity={identity} onCreate={() => undefined} />
        <Roles identity={identity} onCreate={() => undefined} />
      </UIProvider>
    );
    expect(textOf(view)).toContain('New user');
    expect(textOf(view)).toContain('New role');
    expect(textOf(view)).toContain('Clerk');
  });

  test('a user’s page approves them and grants a role', async () => {
    const { sdk, requests } = identityClient();
    const view = await mount(
      <UIProvider client={sdk} permissions={administrator}>
        <UserDetail identity={identity} user={bob} />
      </UIProvider>
    );
    expect(textOf(view)).toContain('The user has no roles.');
    expect(textOf(view)).toContain('Setting the password signs the user out of every session.');
    await click(view, 'Approve the user');
    expect(requests.some(request => request.method === 'POST' && request.url.pathname === `/api/auth/admin/users/${BOB}/approve`)).toBe(true);
    expect(textOf(view)).toContain('Active');
    const roles = hosts(view, 'select', { name: 'roleId' })[0]!;
    expect(roles.findAll((node: any) => node.type === 'option').map((option: any) => option.children.join(''))).toEqual(['Choose…', 'Admin', 'Clerk']);
    await act(async () => roles.props.onChange({ target: { value: CLERK_ROLE } }));
    await click(view, 'Grant the role');
    expect(requests.some(request => request.method === 'PUT' && request.url.pathname === `/api/auth/admin/users/${BOB}/roles/${CLERK_ROLE}`)).toBe(true);
    expect(textOf(view)).toContain('Clerk');
    expect(textOf(view)).not.toContain('The user has no roles.');
  });

  test('the roles, a role’s form, and its delete, which a second click confirms', async () => {
    const { sdk, requests } = identityClient();
    const view = await mount(
      <UIProvider client={sdk} permissions={administrator}>
        <Roles identity={identity} onCreate={() => undefined} />
        <RoleForm identity={identity} role={clerk} />
      </UIProvider>
    );
    expect(textOf(view)).toContain('New role');
    expect(textOf(view)).toContain('identity.users.read, identity.users.write');
    expect(hosts(view, 'input', { name: 'name' })[0]!.props.value).toBe('Clerk');
    await click(view, 'Delete the role');
    expect(requests.some(request => request.method === 'DELETE')).toBe(false);
    await click(view, 'Confirm: delete the role');
    expect(requests.some(request => request.method === 'DELETE' && request.url.pathname === `/api/auth/admin/roles/${CLERK_ROLE}`)).toBe(true);
  });
});

describe('a behavior’s view of an item', () => {
  test('the resource holds its views, and a detail reads each one the caller may read, and again after an action answers the item', async () => {
    expect(ticketResource.views?.map(view => [view.operation, view.use, view.label])).toEqual([[ticketBehaviorsRollupsViewOperation, 'Rollups', 'Rollups']]);
    const { sdk, requests } = clientOf(url => (url.pathname.endsWith('/view') ? { status: 200, body: { values: { tasks: 3 } } } : { status: 200, body: tickets.items[0] }));
    const view = await mount(
      <UIProvider client={sdk} permissions={['tickets.read', 'tickets.write', 'tickets.delete']}>
        <ResourceDetail resource={ticketResource} item={tickets.items[0]} />
      </UIProvider>
    );
    const reads = () => requests.filter(request => request.url.pathname.endsWith('/view'));
    expect(reads().map(request => request.method)).toEqual(['GET']);
    expect(reads()[0]!.url.pathname).toContain(TICKET_A);
    expect(textOf(view)).toContain('Rollups');
    expect(textOf(view)).toContain('Tasks');
    await click(view, 'Watch ticket');
    expect(reads().length).toBe(2);
    // A detail drawn with no client, as a static render is, reads no view.
    const html = renderToStaticMarkup(
      <UIProvider permissions={['tickets.read']}>
        <ResourceDetail resource={ticketResource} item={tickets.items[0]} />
      </UIProvider>
    );
    expect(html).not.toContain('sf-resource-view');
  });
});

describe('OAuth consent and connected apps', () => {
  test('the consent page gives the permissions the caller holds and chooses, and sends the browser where the decision says', async () => {
    expect(consentInput(oauthRequest, ['tickets.read'])).toEqual({ nonce: 'n1' });
    expect(consentInput({ nonce: 'n1', held: ['a', 'b'] }, ['b'])).toEqual({ nonce: 'n1', permissions: ['b'] });
    const { sdk, requests } = identityClient();
    const decided: string[] = [];
    const view = await mount(<OAuthConsent identity={identity} client={sdk} id={GRANT} onDecision={to => decided.push(to)} />);
    const text = textOf(view);
    expect(text).toContain('Ticket Tool asks to use your account');
    expect(text).toContain('Vouched for by');
    expect(text).toContain('tool.test');
    expect(text).toContain('tickets.delete (you do not hold it, so the app does not get it)');
    expect(text).toContain('It asks to stay connected when you are not using it.');
    const boxes = hosts(view, 'input', { type: 'checkbox' });
    expect(boxes.map(box => [box.props.value, box.props.checked, box.props.disabled])).toEqual([
      ['tickets.read', true, false],
      ['tickets.delete', false, true],
    ]);
    await act(async () => boxes[0]!.props.onChange({ target: { checked: false } }));
    expect(hosts(view, 'button', { className: 'sf-consent-allow' })[0]!.props.disabled).toBe(true);
    await act(async () => hosts(view, 'input', { type: 'checkbox' })[0]!.props.onChange({ target: { checked: true } }));
    await click(view, 'Allow');
    expect(requests.find(request => request.url.pathname === `/api/auth/oauth/requests/${GRANT}/approve`)?.body).toEqual({ nonce: 'n1' });
    expect(decided).toEqual(['https://tool.test/back?code=c1&state=s1']);

    const deny = identityClient();
    const denied: string[] = [];
    const second = await mount(<OAuthConsent identity={identity} client={deny.sdk} id={GRANT} onDecision={to => denied.push(to)} />);
    await click(second, 'Deny');
    expect(deny.requests.find(request => request.url.pathname === `/api/auth/oauth/requests/${GRANT}/deny`)?.body).toEqual({ nonce: 'n1' });
    expect(denied).toEqual(['https://tool.test/back?error=access_denied&state=s1']);
  });

  test('the account lists the apps the caller connected, each with a disconnect a second click confirms', async () => {
    const { sdk, requests } = identityClient();
    const view = await mount(<Account identity={identity} client={sdk} />);
    expect(textOf(view)).toContain('Connected apps');
    expect(textOf(view)).toContain('Ticket Tool');
    await click(view, 'Disconnect');
    await click(view, 'Confirm: disconnect');
    expect(requests.some(request => request.method === 'DELETE' && request.url.pathname === `/api/auth/oauth/grants/${GRANT}`)).toBe(true);
  });
});

describe('email confirmation', () => {
  test('sends a code, then confirms the address with it', async () => {
    const { sdk, requests } = identityClient();
    const confirmed: boolean[] = [];
    const view = await mount(<ConfirmEmail identity={identity} client={sdk} onDone={() => confirmed.push(true)} />);
    expect(textOf(view)).toContain('Confirm your email address');
    await click(view, 'Send a code');
    expect(requests.some(request => request.method === 'POST' && request.url.pathname === '/api/auth/email/code')).toBe(true);
    expect(textOf(view)).toContain('A six-digit code is on its way to your email address.');
    await fill(view, { code: '123456' });
    await submit(view);
    expect(requests.find(request => request.url.pathname === '/api/auth/email/confirm')?.body).toEqual({ code: '123456' });
    expect(textOf(view)).toContain('Your email address is confirmed.');
    expect(confirmed).toEqual([true]);
  });
});

describe('role proposals', () => {
  const reviewer = [...admin.permissions, 'identity.roles.review'];

  test('a reviewer sees the pending proposals and approves one; no one else sees them', async () => {
    expect(isRoleProposal(proposal)).toBe(true);
    expect(isRoleProposal(bob)).toBe(false);
    expect(renderToStaticMarkup(<UIProvider permissions={admin.permissions}><RoleProposals identity={identity} /></UIProvider>)).toBe('');
    const { sdk, requests } = identityClient();
    const view = await mount(
      <UIProvider client={sdk} permissions={reviewer}>
        <RoleProposals identity={identity} />
      </UIProvider>
    );
    expect(requests.find(request => request.url.pathname === '/api/auth/admin/role-proposals')?.url.searchParams.get('status')).toBe('pending');
    expect(textOf(view)).toContain('Role proposals');
    await click(view, 'Approve');
    expect(requests.some(request => request.method === 'POST' && request.url.pathname === `/api/auth/admin/role-proposals/${PROPOSAL}/approve`)).toBe(true);
    await act(async () => hosts(view, 'select', { name: 'status' })[0]!.props.onChange({ target: { value: 'approved' } }));
    await settle();
    expect(textOf(view)).toContain('There are no proposals.');
  });

  test('a grant under review says it waits for a reviewer', async () => {
    const { sdk } = identityClient({ [`PUT /api/auth/admin/users/${BOB}/roles/${CLERK_ROLE}`]: { status: 200, body: proposal } });
    const view = await mount(
      <UIProvider client={sdk} permissions={admin.permissions}>
        <UserDetail identity={identity} user={bob} />
      </UIProvider>
    );
    await act(async () => hosts(view, 'select', { name: 'roleId' })[0]!.props.onChange({ target: { value: CLERK_ROLE } }));
    await click(view, 'Grant the role');
    expect(textOf(view)).toContain('The grant is proposed: it waits for a reviewer to approve it.');
  });
});
