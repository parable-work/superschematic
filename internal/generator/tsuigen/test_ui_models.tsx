// The form and record models of fixture-ui-api, and React's components
// over them, run in bun: TestTheGoldenPackageTypeChecksAndRenders copies
// this file into the generated package as ui.test.tsx and runs it there,
// beside the package's SDK and types package and React.
import { describe, expect, test } from 'bun:test';
import { renderToStaticMarkup } from 'react-dom/server';
import { FixtureUiApiSDK, ApiError } from '@schemas/fixture-ui-api-sdk';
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
} from './models';
import {
  decimalToMinor,
  errorsOf,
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
import { Form, OperationForm, RecordTable, RecordView, UIProvider } from './react';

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
    expect(mayTake(orderCancelOrderOperation, ['orders.write'])).toBe(false);
    expect(mayTake(orderCancelOrderOperation, ['orders.write', 'orders.cancel'])).toBe(true);
    expect(mayTake(profileUploadAvatarOperation, undefined)).toBe(true);
    expect(Object.keys(operations).sort()).toEqual(['order.cancelOrder', 'order.placeOrder', 'product.getProduct', 'product.listProducts', 'profile.uploadAvatar']);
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
