// The shop's static site (docs/stack-model.md, section 8.10): it lists
// shop-api's products in stock from the browser, live, and adds one. One
// build serves every environment: loadApis() reads shop-api's public address
// from the config the environment serves at /__superschematic/config.json.
// Deployed, shop-api answers CORS for this site's origin, which its CORS
// field lists; under stack dev, Bun's dev server serves the page and stack
// dev's proxy serves shop-api under /api/shop-api on the same origin (D82).
// The browser carries the shopper's session token itself.
//
// It calls shop-api through the generated TypeScript SDK, which the config
// hands out at shop-api's address, and reads it through the live client
// beside the SDK (#698), which needs no UI library: listProducts is
// @subscribable, so the list is a query of the live client's store, kept
// current by the stream the Go server sends on each change to a product,
// and adding a product shows it at once, before shop-api answers, and takes
// it back if shop-api refuses it. The SDK checks each product's fields
// through superscalar, whose browser build the bundle carries (D55,
// amended), so the page's Content-Security-Policy, where one is set, must
// allow 'wasm-unsafe-eval'.
import { parseCreateProductInputJson, parseProductViewFromJSON, type ProductView } from '@acme/shop-api-types';
import { ShopApiLive, type QueryState } from '@acme/shop-api-sdk/live';
import { loadApis, type Apis } from '../config.generated';

const signIn = document.getElementById('sign-in') as HTMLFormElement | null;
const add = document.getElementById('add-product') as HTMLFormElement | null;
const list = document.getElementById('products');
const status = document.getElementById('status');

/** The products in stock, as listProducts filters them. */
const IN_STOCK = { filter: { inStock: true } };

/** The products the page added that shop-api has not answered yet, by the id each shows with. */
const adding = new Set<string>();

/** The live client of the shopper signed in, and the removal of the page as a reader of its list. */
let session: { live: ShopApiLive; stop: () => void } | undefined;

function say(text: string): void {
  if (status) status.textContent = text;
}

function message(error: unknown): string {
  return error instanceof Error ? error.message : String(error);
}

/** Shows the list's state: loading, its error, or the products, a product not yet added marked so. */
function show(state: QueryState<ProductView[]>): void {
  if (state.status === 'loading') {
    say('Loading products…');
    return;
  }
  if (state.status === 'error') {
    say(state.error.message);
    return;
  }
  list?.replaceChildren(
    ...state.data.map(product => {
      const item = document.createElement('li');
      item.textContent = `${product.name}: ${(product.priceCents / 100).toFixed(2)}${adding.has(product.id) ? ' (adding…)' : ''}`;
      return item;
    })
  );
  // Stale: a write to the product table is not yet answered by the list's stream.
  say(`${state.data.length} products in stock${state.stale ? ', updating…' : ''}`);
}

/** Reads the products in stock live, as the shopper whose session token is token. */
function open(api: Apis['shopApi'], token: string): void {
  session?.stop();
  session?.live.store.close();
  const live = new ShopApiLive(api.client({ auth: { token } }));
  const products = live.product.listProducts(IN_STOCK);
  const stop = products.subscribe(() => show(products.getSnapshot()));
  session = { live, stop };
  show(products.getSnapshot());
}

/**
 * Adds a product: it shows at once in each list of products in stock the
 * page reads, until shop-api answers and the list's stream sends the list
 * with it, and goes if shop-api refuses it.
 */
function addProduct(live: ShopApiLive, form: FormData): Promise<void> {
  const input = parseCreateProductInputJson({
    sku: String(form.get('sku') ?? ''),
    name: String(form.get('name') ?? ''),
    priceCents: Math.round(Number(form.get('price') ?? 0) * 100),
  });
  const shown = parseProductViewFromJSON({ ...input, id: crypto.randomUUID(), inStock: true, imageObject: null });
  adding.add(shown.id);
  return live
    .write('product.createProduct', [input], {
      optimistic: {
        'product.listProducts': (products, [params]) => (params?.filter?.inStock === false ? products : [...products, shown]),
      },
    })
    .then(product => say(`added ${product.name}`))
    .finally(() => adding.delete(shown.id));
}

loadApis().then(
  ({ shopApi }) => {
    say(`shop-api is at ${shopApi.baseUrl}; enter a session token`);
    signIn?.addEventListener('submit', event => {
      event.preventDefault();
      open(shopApi, String(new FormData(signIn).get('token') ?? ''));
    });
    add?.addEventListener('submit', event => {
      event.preventDefault();
      if (!session) {
        say('enter a session token first');
        return;
      }
      try {
        addProduct(session.live, new FormData(add)).catch((error: unknown) => say(message(error)));
      } catch (error) {
        say(message(error));
      }
    });
  },
  (error: unknown) => say(message(error))
);
