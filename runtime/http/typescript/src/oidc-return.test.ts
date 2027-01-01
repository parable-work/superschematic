/*
Where the callback of the OIDC routes sends a browser: the cases of
runtime/http/testdata/oidc_return_parity.json, which the Rust runtime reads
too, and both sets of routes as an API on a site's own origin, behind the
script of a site's Worker on Cloudflare, which puts the API's path before a
bare path the API answers.
*/

import { beforeAll, describe, expect, it } from 'bun:test';
import { readFileSync } from 'node:fs';
import { fileURLToPath } from 'node:url';
import { Hono } from 'hono';
import { base64UrlEncode, createOidcAuthRoutes, createOidcSignInRoutes, type OidcConfig } from './oidc.js';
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
function routesOf(routes: Routes, options: Partial<OidcConfig> & { readonly refusalReturnTo?: string }, issued: { nonce: string }): Hono {
  const all = {
    issuerUrl: ISSUER,
    clientId: CLIENT_ID,
    redirectUri: REDIRECT_URI,
    sessionSecret: 'super-secret-session-key-at-least-32-chars',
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
