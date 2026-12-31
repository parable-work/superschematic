/**
 * The service keys of a self-hosted workerd bundle (docs/stack-model.md,
 * section 22): the Ed25519 key each server, job and worker of the bundle
 * signs its calls to the bundle's other servers with. A key is made when it
 * is first asked for, which is within a request, since workerd gives no
 * random values while a module loads. Only this module holds it, so nothing
 * stores it and it ends with the process.
 *
 *   GET  /keys/<caller>                        the caller's public key, as a JWKS
 *   POST /token   {"caller": …, "audience": …}  a token signed as the caller
 *
 * A multi-isolate bundle runs it as a Worker of its own, and the props of
 * each server's binding to it name the one caller that server signs as. A
 * composed bundle's entrypoint imports it. The runtime's ./workers entry asks
 * it (workerdServiceCredential, workerdServiceKeys).
 */

/** How long a token lives, as on every target that signs one. */
const LIFETIME_SECONDS = 300;

const encoder = new TextEncoder();

/**
 * Requests share the promise of a key: making one waits on nothing outside the
 * isolate, so none is left pending by a request that ends.
 *
 * @type {Map<string, Promise<{ privateKey: CryptoKey, jwk: { kty: 'OKP', crv: 'Ed25519', kid: string, x: string } }>>}
 */
const keys = new Map();

/** @param {ArrayBuffer | Uint8Array} bytes */
function base64url(bytes) {
  return btoa(String.fromCharCode(...new Uint8Array(bytes)))
    .replaceAll('+', '-')
    .replaceAll('/', '_')
    .replace(/=+$/u, '');
}

/** @param {string} caller */
function keyOf(caller) {
  let key = keys.get(caller);
  if (key === undefined) {
    key = makeKey();
    keys.set(caller, key);
    key.catch(() => keys.delete(caller));
  }
  return key;
}

async function makeKey() {
  const { publicKey, privateKey } = await crypto.subtle.generateKey({ name: 'Ed25519' }, false, ['sign', 'verify']);
  const { x } = await crypto.subtle.exportKey('jwk', publicKey);
  // The key's RFC 7638 thumbprint, the kid of every signed service token.
  const kid = base64url(await crypto.subtle.digest('SHA-256', encoder.encode(JSON.stringify({ crv: 'Ed25519', kty: 'OKP', x }))));
  return { privateKey, jwk: { kty: 'OKP', crv: 'Ed25519', kid, x } };
}

/**
 * @param {string} caller
 * @param {string} audience
 */
async function sign(caller, audience) {
  const { privateKey, jwk } = await keyOf(caller);
  const iat = Math.floor(Date.now() / 1000);
  const jti = base64url(crypto.getRandomValues(new Uint8Array(16)));
  const signed = [
    { alg: 'EdDSA', kid: jwk.kid, typ: 'JWT' },
    { iss: caller, sub: caller, aud: audience, iat, exp: iat + LIFETIME_SECONDS, jti },
  ]
    .map(part => base64url(encoder.encode(JSON.stringify(part))))
    .join('.');
  return signed + '.' + base64url(await crypto.subtle.sign({ name: 'Ed25519' }, privateKey, encoder.encode(signed)));
}

/**
 * Answers a request of the bundle's own code. signs says which callers it
 * may sign as.
 *
 * @param {Request} request
 * @param {(caller: string) => boolean} signs
 * @returns {Promise<Response>}
 */
export async function serviceKeys(request, signs) {
  const { pathname } = new URL(request.url);
  if (request.method === 'GET' && pathname.startsWith('/keys/')) {
    const { jwk } = await keyOf(decodeURIComponent(pathname.slice('/keys/'.length)));
    return Response.json({ keys: [jwk] });
  }
  if (request.method === 'POST' && pathname === '/token') {
    const { caller, audience } = await request.json();
    if (typeof caller !== 'string' || typeof audience !== 'string' || !signs(caller)) {
      return new Response('this binding does not sign as ' + String(caller) + '\n', { status: 403 });
    }
    return new Response(await sign(caller, audience));
  }
  return new Response('not found\n', { status: 404 });
}

export default {
  /**
   * @param {Request} request
   * @param {unknown} _env
   * @param {{ readonly props?: { readonly signs?: string } }} ctx
   */
  fetch(request, _env, ctx) {
    const as = ctx.props?.signs;
    return serviceKeys(request, caller => as !== undefined && caller === as);
  },
};
