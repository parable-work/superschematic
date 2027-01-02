/*
Where the callback of the OIDC routes sends a browser: the cases of
runtime/http/testdata/oidc_return_parity.json, which the Rust runtime reads
too, and both sets of routes as an API on a site's own origin, behind the
script of a site's Worker on Cloudflare, which puts the API's path before a
bare path the API answers.
*/

import { beforeAll, describe, expect, it, spyOn } from 'bun:test';
import { readFileSync } from 'node:fs';
import { fileURLToPath } from 'node:url';
import { Hono } from 'hono';
import { base64UrlEncode, createOidcAuthRoutes, createOidcSignInRoutes, OidcSessionCipher, pkceChallengeS256, type OidcVerifierOptions } from './oidc.js';
import type { PublicJwk } from './serviceauth.js';

interface ReturnCase {
  readonly name: string;
  readonly redirectUri?: string;
  readonly defaultReturnTo?: string;
  readonly returnTo?: string;
  readonly want: string;
}
interface RefusalCase {
  readonly name: string;
  readonly redirectUri?: string;
  readonly refusalReturnTo: string;
  readonly want: string;
}
const corpus = JSON.parse(readFileSync(fileURLToPath(new URL('../../testdata/oidc_return_parity.json', import.meta.url)), 'utf8')) as {
  readonly returns: readonly ReturnCase[];
  readonly refusals: readonly RefusalCase[];
};

const ISSUER = 'https://login.example.net';
const CLIENT_ID = 'client-1';
const SESSION_SECRET = 'super-secret-session-key-at-least-32-chars';
const REDIRECT_URI = 'https://app.example.com/auth/callback';
const ROUTES = ['the backend-for-frontend routes', 'the sign-in routes'] as const;
type Routes = (typeof ROUTES)[number];

let pair: CryptoKeyPair;
let jwk: PublicJwk;
beforeAll(async () => {
  pair = (await crypto.subtle.generateKey({ name: 'ECDSA', namedCurve: 'P-256' }, true, ['sign', 'verify'])) as CryptoKeyPair;
  jwk = { ...(await crypto.subtle.exportKey('jwk', pair.publicKey)), kid: 'key-1', alg: 'ES256', use: 'sig' } as PublicJwk;
});

async function token(typ: string, nonce: string): Promise<string> {
  const now = Math.floor(Date.now() / 1000);
  const claims = { iss: ISSUER, sub: 'subject-1', aud: CLIENT_ID, iat: now, exp: now + 300, nonce, email: 'ada@acme.test', email_verified: true };
  const segment = (value: object) => base64UrlEncode(new TextEncoder().encode(JSON.stringify(value)));
  const input = `${segment({ alg: 'ES256', kid: 'key-1', typ })}.${segment(claims)}`;
  const signature = await crypto.subtle.sign({ name: 'ECDSA', hash: 'SHA-256' }, pair.privateKey, new TextEncoder().encode(input));
  return `${input}.${base64UrlEncode(new Uint8Array(signature))}`;
}

/** The routes, against an issuer that answers tokens with the nonce issued holds. */
function routesOf(routes: Routes, options: Partial<OidcVerifierOptions> & { readonly refusalReturnTo?: string }, issued: { nonce: string }): Hono {
  const all = {
    issuerUrl: ISSUER,
    clientId: CLIENT_ID,
    redirectUri: REDIRECT_URI,
    sessionSecret: SESSION_SECRET,
    staticKeys: [jwk],
    fetch: (async () => Response.json({ access_token: await token('at+jwt', issued.nonce), id_token: await token('JWT', issued.nonce) })) as unknown as typeof fetch,
    ...options,
  };
  if (routes === 'the backend-for-frontend routes') return createOidcAuthRoutes(all);
  const identity = { issueSession: async () => ({ token: 'session-1' }), sessionCookie: (value: string) => `session=${value}` };
  return createOidcSignInRoutes({ ...all, identity, resolveUser: () => 'ada' });
}

type Send = (url: string, headers?: Record<string, string>) => Response | Promise<Response>;

/** Runs a login at the routes mounted beside redirectUri, and the callback the issuer sends the browser to. */
async function signIn(send: Send, redirectUri: string, issued: { nonce: string }, returnTo?: string): Promise<Response> {
  const at = new URL(redirectUri);
  const login = new URL(at.pathname.replace(/callback$/u, 'login'), at);
  if (returnTo !== undefined) login.searchParams.set('return_to', returnTo);
  const started = await send(login.href);
  expect(started.status).toBe(302);
  const sent = new URL(started.headers.get('location')!).searchParams;
  issued.nonce = sent.get('nonce')!;
  at.searchParams.set('code', 'code-1');
  at.searchParams.set('state', sent.get('state')!);
  return send(at.href, { cookie: started.headers.getSetCookie()[0]!.split(';')[0]! });
}

// Drive either abort signal while the in-process token endpoint has the
// request. Keep the simulated deadline local to this request.
async function interruptExchange(
  source: 'client' | 'timeout',
  run: (fetcher: typeof fetch, signal: AbortSignal) => Promise<Response>
) {
  const client = new AbortController();
  const deadline = new AbortController();
  const timeout = spyOn(AbortSignal, 'timeout').mockReturnValue(deadline.signal);
  const calls: RequestInit[] = [];
  const fetcher = (async (_url: string, init: RequestInit) => {
    calls.push(init);
    (source === 'client' ? client : deadline).abort(new Error(source));
    init.signal?.throwIfAborted();
    throw new Error('token exchange was not interrupted');
  }) as unknown as typeof fetch;
  try {
    const response = await run(fetcher, client.signal);
    expect(timeout).toHaveBeenCalledWith(10_000);
    expect(calls).toHaveLength(1);
    const post = calls[0]!;
    expect(post.signal?.aborted).toBe(true);
    expect(post.signal?.reason.message).toBe(source);
    return { response, post, form: new URLSearchParams(post.body as string) };
  } finally {
    timeout.mockRestore();
  }
}

describe('authorization code exchange', () => {
  for (const routes of ROUTES) {
    const builtIn = routes === 'the sign-in routes';
    for (const source of ['client', 'timeout'] as const) {
      it(`${routes}: ${source} cancellation reaches the token endpoint`, async () => {
        let challenge: string | null = null;
        const { response, post, form } = await interruptExchange(source, async (fetch, signal) => {
          const app = routesOf(routes, { fetch }, { nonce: '' });
          const login = await app.request('/login');
          const query = new URL(login.headers.get('location')!).searchParams;
          challenge = query.get('code_challenge');
          const cookie = login.headers.getSetCookie()[0]!.split(';')[0]!;
          return app.request(`/callback?code=one&state=${query.get('state')}`, { headers: { cookie }, signal });
        });
        expect(post.redirect).toBe(builtIn ? 'manual' : undefined);
        expect(form.get('client_id')).toBe(CLIENT_ID);
        expect(form.get('code')).toBe('one');
        expect(form.get('redirect_uri')).toBe(REDIRECT_URI);
        expect(await pkceChallengeS256(form.get('code_verifier')!)).toBe(challenge);
        expect(response.status).toBe(401);
        expect(await response.json()).toEqual({
          error: 'authentication_failed',
          error_description: builtIn ? "The identity provider's answer did not verify" : source,
        });
        const cookies = response.headers.getSetCookie();
        expect(cookies).toHaveLength(1);
        expect(cookies[0]).toStartWith('oidc_session_tx=;');
        expect(cookies[0]!.includes('Secure')).toBe(builtIn);
      });
    }

    it(`${routes}: provider errors retain the route's state checks and response`, async () => {
      const app = routesOf(routes, {}, { nonce: '' });
      const response = await app.request('/callback?error=access_denied&error_description=cancelled');
      expect(response.status).toBe(400);
      expect(response.headers.get('cache-control')).toBe(builtIn ? 'no-store' : null);
      expect(await response.json()).toEqual(builtIn
        ? { error: 'invalid_request', error_description: 'Missing authorization state' }
        : { error: 'access_denied', error_description: 'cancelled' });
    });
  }

  it('refresh and automatic renewal share the token deadline and keep their own 401 responses', async () => {
    const sealed = await new OidcSessionCipher(SESSION_SECRET).seal({ accessToken: 'expired', refreshToken: 'refresh', expiresAt: 0 });
    const headers = { cookie: `oidc_session=${sealed}` };
    for (const path of ['/refresh', '/me']) {
      const { response, form } = await interruptExchange('timeout', async (fetch, signal) => {
        const app = routesOf('the backend-for-frontend routes', { fetch }, { nonce: '' });
        return app.request(path, { method: path === '/refresh' ? 'POST' : 'GET', headers, signal });
      });
      expect(form.get('grant_type')).toBe('refresh_token');
      expect(form.get('refresh_token')).toBe('refresh');
      expect(response.status).toBe(401);
      expect(await response.json()).toEqual(path === '/refresh' ? { error: 'refresh_failed' } : { authenticated: false });
      expect(response.headers.getSetCookie()[0]).toStartWith('oidc_session=;');
    }
  });
});

describe('where the callback sends the browser', () => {
  for (const routes of ROUTES) {
    for (const { name, returnTo, want, redirectUri = REDIRECT_URI, ...options } of corpus.returns) {
      it(`${routes}: ${name}`, async () => {
        const issued = { nonce: '' };
        const app = new Hono().route(new URL(redirectUri).pathname.replace(/\/callback$/u, ''), routesOf(routes, { ...options, redirectUri }, issued));
        const answer = await signIn((url, headers) => app.request(url, { headers }), redirectUri, issued, returnTo);
        expect([answer.status, answer.headers.get('location')]).toEqual([302, want]);
      });
    }
  }

  for (const { name, want, ...options } of corpus.refusals) {
    it(`a refusal: ${name}`, async () => {
      const app = routesOf('the sign-in routes', options, { nonce: '' });
      const answer = await app.request('/callback?code=code-1&state=other', { headers: { cookie: 'oidc_session_tx=v1.other' } });
      expect([answer.status, answer.headers.get('location')]).toEqual([302, want]);
    });
  }

  it("names the redirect URI's origin, whatever host the request names", async () => {
    const redirectUri = 'http://localhost:5173/auth/callback';
    const forged = { host: 'evil.example', 'x-forwarded-host': 'evil.example', 'x-forwarded-proto': 'https', forwarded: 'host=evil.example' };
    for (const routes of ROUTES) {
      const issued = { nonce: '' };
      const app = new Hono().route('/auth', routesOf(routes, { redirectUri, refusalReturnTo: '/sign-in' }, issued));
      // The same server at another of its names, as 127.0.0.1 is localhost's.
      const send: Send = (url, headers) => app.request(url.replace('localhost', '127.0.0.1'), { headers: { ...headers, ...forged } });
      expect((await signIn(send, redirectUri, issued, '/reports')).headers.get('location')).toBe('http://localhost:5173/reports');
    }
    // A login begun at 127.0.0.1 left its cookie there: the callback at localhost refuses it, and stays at localhost.
    const app = routesOf('the sign-in routes', { redirectUri, refusalReturnTo: '/sign-in' }, { nonce: '' });
    const refused = await app.request('http://localhost:5173/callback?code=code-1&state=state-1');
    expect(refused.headers.get('location')).toBe('http://localhost:5173/sign-in?signin_error=invalid_request');
  });

  it('needs a redirect URI that has an origin', () => {
    for (const routes of ROUTES) {
      for (const redirectUri of ['/auth/callback', 'app.example.com/auth/callback', 'com.example.app:/callback']) {
        expect(() => routesOf(routes, { redirectUri }, { nonce: '' })).toThrow('redirectUri');
      }
    }
  });
});

describe("an API on a site's own origin, behind the site's Worker", () => {
  const SITE = 'https://app.example.com';
  const API = '/api/people-api';

  /** The deployed script, and the routes it forwards to with the API's path taken off. */
  async function behindTheSite(routes: Routes, issued: { nonce: string }): Promise<Send> {
    const { default: site } = (await import('../../../../extensions/cloudflare/site.js' as string)) as {
      default: { fetch(request: Request, env: object): Promise<Response> };
    };
    const api = new Hono()
      .route('/auth', routesOf(routes, { redirectUri: `${SITE}${API}/auth/callback`, refusalReturnTo: '/sign-in' }, issued))
      .get('/old', c => c.redirect('/new'));
    const env = {
      SITE_ORIGIN: JSON.stringify([{ path: API, binding: 'PEOPLE_API' }]),
      PEOPLE_API: { fetch: (url: URL, init: RequestInit) => api.request(url.href, init) },
    };
    return (url, headers) => site.fetch(new Request(url, { headers }), env);
  }

  for (const routes of ROUTES) {
    it(`${routes}: reach the site's pages and the API's own`, async () => {
      const issued = { nonce: '' };
      const send = await behindTheSite(routes, issued);
      // The script does put the API's path before a bare path.
      expect((await send(`${SITE}${API}/old`)).headers.get('location')).toBe(`${API}/new`);
      for (const path of ['/reports?tab=1', '/', `${API}/oauth/consent?request=7`]) {
        const answer = await signIn(send, `${SITE}${API}/auth/callback`, issued, path);
        expect([answer.status, answer.headers.get('location')]).toEqual([302, SITE + path]);
      }
    });
  }

  it("the sign-in routes: a refusal reaches the site's page", async () => {
    const send = await behindTheSite('the sign-in routes', { nonce: '' });
    const answer = await send(`${SITE}${API}/auth/callback?code=code-1`);
    expect([answer.status, answer.headers.get('location')]).toEqual([302, `${SITE}/sign-in?signin_error=invalid_request`]);
  });
});
