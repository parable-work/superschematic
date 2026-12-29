import { Database } from 'bun:sqlite';
import { afterEach, describe, expect, it } from 'bun:test';
import { Hono } from 'hono';
import {
  base64UrlEncode,
  createOidcAuthRoutes,
  createOidcSignInRoutes,
  googleOidc,
  OidcSessionCipher,
  OidcTokenVerifier,
  pkceChallengeS256,
  type OidcSessionService,
  type OidcSignInRoutesOptions,
} from './oidc.js';
import { forbidden, HttpProblem } from './problem.js';
import type { PublicJwk } from './serviceauth.js';
import { bunSqlite, IdentityService, sqliteIdentityStore, type IssuedSession } from './identity/index.js';
import { descriptorJSON, sqliteDDL } from './identity/fixture.testing.js';

const GOOGLE = 'https://accounts.google.com';
const ISSUER = 'https://login.example.com';
const CLIENT_ID = 'client-1.apps.example.com';
const SESSION_SECRET = 'super-secret-session-key-at-least-32-chars';
const NOW = 1_700_000_000_000;
const NOW_SEC = NOW / 1000;

/** What an IdentityService must be, once it issues sessions: the routes take one as it is. */
type SessionIssuer = IdentityService & { issueSession(userId: string, transport?: 'bearer' | 'cookie'): Promise<IssuedSession> };
const takesTheService = (service: SessionIssuer): OidcSessionService => service;
void takesTheService;

type Json = Record<string, unknown>;
const enc = new TextEncoder();
const segment = (value: unknown) => base64UrlEncode(enc.encode(JSON.stringify(value)));

interface Key {
  readonly jwk: PublicJwk;
  sign(header: Json, payload: Json): Promise<string>;
}

async function makeKey(algorithm: 'ES256' | 'RS256', kid: string, bits = 2048): Promise<Key> {
  const generate =
    algorithm === 'ES256'
      ? { name: 'ECDSA', namedCurve: 'P-256' }
      : { name: 'RSASSA-PKCS1-v1_5', modulusLength: bits, publicExponent: new Uint8Array([1, 0, 1]), hash: 'SHA-256' };
  const pair = (await crypto.subtle.generateKey(generate, true, ['sign', 'verify'])) as CryptoKeyPair;
  const { kty, crv, x, y, n, e } = await crypto.subtle.exportKey('jwk', pair.publicKey);
  const signAs = algorithm === 'ES256' ? { name: 'ECDSA', hash: 'SHA-256' } : { name: 'RSASSA-PKCS1-v1_5' };
  return {
    jwk: JSON.parse(JSON.stringify({ kty, crv, x, y, n, e, kid, use: 'sig', alg: algorithm })) as PublicJwk,
    async sign(header, payload) {
      const input = `${segment({ alg: algorithm, kid, typ: 'JWT', ...header })}.${segment(payload)}`;
      return `${input}.${base64UrlEncode(new Uint8Array(await crypto.subtle.sign(signAs, pair.privateKey, enc.encode(input))))}`;
    },
  };
}

const rsa = await makeKey('RS256', 'rsa-1');
const ec = await makeKey('ES256', 'ec-1');

const idClaims = (issuer: string, extra: Json = {}): Json => ({
  iss: issuer,
  sub: 'subject-1',
  aud: CLIENT_ID,
  azp: CLIENT_ID,
  iat: NOW_SEC,
  exp: NOW_SEC + 3600,
  email: 'ada@acme.test',
  email_verified: true,
  hd: 'acme.test',
  name: 'Ada',
  ...extra,
});

const discoveryOf = (issuer: string, extra: Json = {}): Json => ({
  issuer,
  authorization_endpoint: 'https://signin.example.net/o/authorize',
  token_endpoint: 'https://tokens.example.net/token',
  revocation_endpoint: 'https://tokens.example.net/revoke',
  jwks_uri: 'https://keys.example.net/certs',
  ...extra,
});

describe('oidc algorithms', () => {
  const verifierOf = (algorithms: readonly string[] | undefined, staticKeys: readonly PublicJwk[]) =>
    new OidcTokenVerifier({ issuerUrl: ISSUER, clientId: CLIENT_ID, now: () => NOW, staticKeys, ...(algorithms ? { algorithms } : {}) });
  const unauthorized = { status: 401 };

  it('verifies each algorithm that is accepted, and ES256 alone by default', async () => {
    const [es, rs] = await Promise.all([ec.sign({}, idClaims(ISSUER)), rsa.sign({}, idClaims(ISSUER))]);
    const both = verifierOf(['ES256', 'RS256'], [ec.jwk, rsa.jwk]);
    expect((await both.verifyIdToken(es)).sub).toBe('subject-1');
    expect((await both.verifyIdToken(rs)).sub).toBe('subject-1');
    const access = await rsa.sign({ typ: 'at+jwt' }, idClaims(ISSUER));
    expect((await both.verifyAccessToken(access)).sub).toBe('subject-1');

    const byDefault = verifierOf(undefined, [ec.jwk, rsa.jwk]);
    expect((await byDefault.verifyIdToken(es)).sub).toBe('subject-1');
    await expect(byDefault.verifyIdToken(rs)).rejects.toMatchObject(unauthorized);
    await expect(verifierOf(['RS256'], [ec.jwk, rsa.jwk]).verifyIdToken(es)).rejects.toMatchObject(unauthorized);
  });

  it('refuses none, HMAC and a tampered signature', async () => {
    const verifier = verifierOf(['ES256', 'RS256'], [ec.jwk, rsa.jwk]);
    const payload = segment(idClaims(ISSUER));
    for (const alg of ['none', 'None', 'HS256', 'RS384', 'PS256', '', 'toString', undefined, ['RS256']]) {
      const token = `${segment({ alg, kid: 'rsa-1', typ: 'JWT' })}.${payload}.${base64UrlEncode(new Uint8Array(64))}`;
      await expect(verifier.verifyIdToken(token)).rejects.toMatchObject(unauthorized);
    }
    await expect(verifier.verifyIdToken(`${segment({ alg: 'none', kid: 'rsa-1', typ: 'JWT' })}.${payload}.`)).rejects.toMatchObject(unauthorized);

    // The public key as an HMAC secret.
    const secret = await crypto.subtle.importKey('raw', enc.encode(JSON.stringify(rsa.jwk)), { name: 'HMAC', hash: 'SHA-256' }, false, ['sign']);
    const input = `${segment({ alg: 'HS256', kid: 'rsa-1', typ: 'JWT' })}.${payload}`;
    const mac = base64UrlEncode(new Uint8Array(await crypto.subtle.sign('HMAC', secret, enc.encode(input))));
    await expect(verifier.verifyIdToken(`${input}.${mac}`)).rejects.toMatchObject(unauthorized);

    const good = await rsa.sign({}, idClaims(ISSUER));
    const [head, , signature] = good.split('.');
    await expect(verifier.verifyIdToken(`${head}.${segment(idClaims(ISSUER, { sub: 'other' }))}.${signature}`)).rejects.toMatchObject(unauthorized);
  });

  it('holds a key to the algorithm of its type', async () => {
    const verifier = verifierOf(['ES256', 'RS256'], [ec.jwk, rsa.jwk]);
    // Each token names the other type's key.
    await expect(verifier.verifyIdToken(await rsa.sign({ kid: 'ec-1' }, idClaims(ISSUER)))).rejects.toMatchObject(unauthorized);
    await expect(verifier.verifyIdToken(await ec.sign({ kid: 'rsa-1' }, idClaims(ISSUER)))).rejects.toMatchObject(unauthorized);
    // Each token names the other algorithm over its own key.
    await expect(verifier.verifyIdToken(await rsa.sign({ alg: 'ES256' }, idClaims(ISSUER)))).rejects.toMatchObject(unauthorized);
    await expect(verifier.verifyIdToken(await ec.sign({ alg: 'RS256' }, idClaims(ISSUER)))).rejects.toMatchObject(unauthorized);
  });

  it("honours a key's alg and use, and leaves out a private or a small one", async () => {
    const token = await rsa.sign({}, idClaims(ISSUER));
    const { alg: _alg, use: _use, ...bare } = rsa.jwk;
    expect((await verifierOf(['RS256'], [bare as PublicJwk]).verifyIdToken(token)).sub).toBe('subject-1');
    for (const extra of [{ alg: 'RS512' }, { alg: 'ES256' }, { use: 'enc' }, { d: 'AQAB' }]) {
      const verifier = verifierOf(['ES256', 'RS256'], [{ ...rsa.jwk, ...extra } as PublicJwk]);
      await expect(verifier.verifyIdToken(token)).rejects.toMatchObject(unauthorized);
    }
    const small = await makeKey('RS256', 'small', 1024);
    await expect(verifierOf(['RS256'], [small.jwk]).verifyIdToken(await small.sign({}, idClaims(ISSUER)))).rejects.toMatchObject(unauthorized);
    // Leading zeros make no key larger.
    const padded = { ...small.jwk, n: base64UrlEncode(new Uint8Array([...new Uint8Array(128), ...Buffer.from(small.jwk.n!, 'base64url')])) };
    await expect(verifierOf(['RS256'], [padded]).verifyIdToken(await small.sign({}, idClaims(ISSUER)))).rejects.toMatchObject(unauthorized);
  });

  it('refuses to build with an algorithm it does not know, or none', () => {
    expect(() => verifierOf(['none'], [])).toThrow('not supported');
    expect(() => verifierOf(['HS256'], [])).toThrow('not supported');
    expect(() => verifierOf([], [])).toThrow('at least one');
  });
});

describe('oidc discovery', () => {
  /** A verifier whose fetches answer `documents` by URL, an Error thrown. */
  function discovering(issuer: string, documents: Record<string, unknown>, extra: Json = {}) {
    const clock = { now: NOW };
    const fetched: string[] = [];
    const verifier = new OidcTokenVerifier({
      issuerUrl: issuer,
      clientId: CLIENT_ID,
      discovery: true,
      algorithms: ['RS256'],
      now: () => clock.now,
      fetchKeys: async url => {
        fetched.push(url);
        const found = documents[url];
        if (found === undefined || found instanceof Error) throw found ?? new Error('404');
        return found;
      },
      ...extra,
    });
    return { verifier, fetched, clock, documents };
  }
  const WELL_KNOWN = `${ISSUER}/.well-known/openid-configuration`;
  const CERTS = 'https://keys.example.net/certs';

  it('reads the endpoints and the keys the document names, in one fetch for callers at once', async () => {
    const { verifier, fetched, clock } = discovering(ISSUER, { [WELL_KNOWN]: discoveryOf(ISSUER), [CERTS]: { keys: [rsa.jwk] } });
    const answers = await Promise.all([verifier.endpoints(), verifier.endpoints(), verifier.endpoints()]);
    expect(fetched).toEqual([WELL_KNOWN]);
    expect(answers[2]).toEqual({
      authorizationEndpoint: 'https://signin.example.net/o/authorize',
      tokenEndpoint: 'https://tokens.example.net/token',
      revocationEndpoint: 'https://tokens.example.net/revoke',
      jwksUri: CERTS,
    });
    await verifier.verifyIdToken(await rsa.sign({}, idClaims(ISSUER)));
    expect(fetched).toEqual([WELL_KNOWN, CERTS]);
    clock.now += 59 * 60_000;
    await verifier.endpoints();
    expect(fetched.length).toBe(2);
    clock.now += 60_000;
    await verifier.endpoints();
    expect(fetched).toEqual([WELL_KNOWN, CERTS, WELL_KNOWN]);
  });

  it('answers 503 while the document cannot be read, and keeps one it has for a day', async () => {
    const run = discovering(ISSUER, {});
    await expect(run.verifier.endpoints()).rejects.toMatchObject({ status: 503 });
    await expect(run.verifier.verifyIdToken(await rsa.sign({}, idClaims(ISSUER)))).rejects.toMatchObject({ status: 503 });
    run.documents[WELL_KNOWN] = discoveryOf(ISSUER);
    const { tokenEndpoint } = await run.verifier.endpoints();
    delete run.documents[WELL_KNOWN];
    run.clock.now += 2 * 60 * 60_000;
    expect((await run.verifier.endpoints()).tokenEndpoint).toBe(tokenEndpoint);
    const before = run.fetched.length;
    await run.verifier.endpoints();
    expect(run.fetched.length).toBe(before);
    run.clock.now += 22 * 60 * 60_000;
    await expect(run.verifier.endpoints()).rejects.toMatchObject({ status: 503 });
  });

  it('refuses a document of another issuer, or one with an endpoint that is not https', async () => {
    for (const extra of [
      { issuer: 'https://other.example.com' },
      { issuer: `${ISSUER}/` },
      { issuer: undefined },
      { token_endpoint: 'http://tokens.example.net/token' },
      { token_endpoint: 'http://localhost/token' },
      { token_endpoint: undefined },
      { jwks_uri: 'http://keys.example.net/certs' },
      { authorization_endpoint: 'javascript:alert(1)' },
      { authorization_endpoint: '/authorize' },
      { revocation_endpoint: 'http://tokens.example.net/revoke' },
      { token_endpoint: 'https://user:pass@tokens.example.net/token' },
    ]) {
      const { verifier } = discovering(ISSUER, { [WELL_KNOWN]: discoveryOf(ISSUER, extra) });
      await expect(verifier.endpoints()).rejects.toMatchObject({ status: 503 });
    }
    const { verifier } = discovering(ISSUER, { [WELL_KNOWN]: [] });
    await expect(verifier.endpoints()).rejects.toMatchObject({ status: 503 });
  });

  it('takes http endpoints from an issuer on this machine alone', async () => {
    const local = 'http://localhost:8080/realms/dev';
    const documents = { [`${local}/.well-known/openid-configuration`]: discoveryOf(local, { token_endpoint: `${local}/token` }) };
    expect((await discovering(local, documents).verifier.endpoints()).tokenEndpoint).toBe(`${local}/token`);
    for (const issuer of ['http://login.example.com', 'http://localhost.example.com', 'http://127.0.0.1.example.com']) {
      expect(() => discovering(issuer, {})).toThrow('https URL');
    }
  });

  it('lets an explicit jwksUrl win, and needs no document to verify then', async () => {
    const jwksUrl = 'https://mirror.example.net/jwks';
    const { verifier, fetched } = discovering(ISSUER, { [jwksUrl]: { keys: [rsa.jwk] }, [WELL_KNOWN]: discoveryOf(ISSUER) }, { jwksUrl });
    await verifier.verifyIdToken(await rsa.sign({}, idClaims(ISSUER)));
    expect(fetched).toEqual([jwksUrl]);
    expect((await verifier.endpoints()).jwksUri).toBe(jwksUrl);
  });

  it('gives the backend-for-frontend routes their endpoints, and logout revokes nothing without one', async () => {
    const documents: Record<string, unknown> = { [WELL_KNOWN]: discoveryOf(ISSUER, { revocation_endpoint: undefined }) };
    const calls: string[] = [];
    const clock = { now: NOW };
    const app = createOidcAuthRoutes({
      issuerUrl: ISSUER,
      clientId: CLIENT_ID,
      redirectUri: 'https://app.example.com/auth/callback',
      sessionSecret: SESSION_SECRET,
      discovery: true,
      now: () => clock.now,
      fetchKeys: async url => documents[url] ?? Promise.reject(new Error('404')),
      fetch: (async (url: string) => {
        calls.push(url);
        return new Response('{}', { status: 400 });
      }) as unknown as typeof fetch,
    });
    const login = await app.request('/login');
    expect(login.headers.get('location')).toStartWith('https://signin.example.net/o/authorize?response_type=code&');
    const sealed = await new OidcSessionCipher(SESSION_SECRET).seal({ accessToken: 'a.b.c', refreshToken: 'r', expiresAt: 0 });
    const headers = { cookie: `oidc_session=${sealed}` };
    expect((await app.request('/logout', { method: 'POST', headers })).status).toBe(200);
    expect(calls).toEqual([]);
    expect((await app.request('/refresh', { method: 'POST', headers })).status).toBe(401);
    expect(calls).toEqual(['https://tokens.example.net/token']);

    delete documents[WELL_KNOWN];
    clock.now += 25 * 60 * 60_000;
    expect((await app.request('/login')).status).toBe(503);
    const refresh = await app.request('/refresh', { method: 'POST', headers });
    expect(refresh.status).toBe(503);
    expect(refresh.headers.get('set-cookie')).toBeNull();
  });
});

const databases: Database[] = [];
afterEach(() => {
  for (const db of databases.splice(0)) db.close();
});

/** The built-in user model over SQLite, with Ada, a disabled and a pending user, and a service without passwords. */
async function builtInUsers() {
  const db = new Database(':memory:');
  databases.push(db);
  db.exec(sqliteDDL);
  const store = sqliteIdentityStore(bunSqlite(db), descriptorJSON);
  const at = new Date(NOW);
  const now = () => new Date(NOW);
  const user = async (login: string, extra: { pending?: boolean } = {}) =>
    (await store.createUser({ login, name: login, passwordHash: '', at, ...extra })).id;
  const [ada, disabled] = [await user('ada@acme.test'), await user('gone@acme.test')];
  await user('waits@acme.test', { pending: true });
  await store.setDisabled(disabled, true, at);
  const service = new IdentityService({ store, now, passwords: false });
  /** The sessions started: a refused call is not one. */
  const issued: { userId: string; transport?: string }[] = [];
  const identity: OidcSessionService = {
    sessionCookie: token => service.sessionCookie(token),
    userOfLogin: login => service.userOfLogin(login),
    async issueSession(userId, transport) {
      const session = await service.issueSession(userId, transport);
      issued.push({ userId, transport });
      return session;
    },
  };
  return { ada, disabled, service, store, identity, issued };
}

interface Flow {
  readonly options?: Partial<OidcSignInRoutesOptions>;
  readonly claims?: Json;
  readonly header?: Json;
  /** Changes the callback's request. */
  readonly callback?: (request: { state: string; cookie: string; query: URLSearchParams }) => void;
  readonly returnTo?: string;
  readonly token?: () => Response;
  readonly now?: { value: number };
  readonly signWith?: Key;
}

const GOOGLE_OPTIONS = googleOidc({
  clientId: CLIENT_ID,
  clientSecret: 'secret-1',
  redirectUri: 'https://app.example.com/auth/google/callback',
  allowedDomains: ['acme.test'],
});

/** Mounts the routes against an issuer in this process, and runs a login and its callback. */
async function signIn(identity: OidcSessionService, flow: Flow = {}) {
  const clock = flow.now ?? { value: NOW };
  const posts: { url: string; form: URLSearchParams; init: RequestInit }[] = [];
  let sent = new URL('https://unset.example.com');
  const options: OidcSignInRoutesOptions = {
    ...GOOGLE_OPTIONS,
    sessionSecret: SESSION_SECRET,
    identity,
    now: () => clock.value,
    fetchKeys: async url => {
      const issuer = options.issuerUrl;
      if (url === `${issuer}/.well-known/openid-configuration`) return discoveryOf(issuer);
      if (url === 'https://keys.example.net/certs') return { keys: [rsa.jwk, ec.jwk] };
      throw new Error(`unexpected ${url}`);
    },
    fetch: (async (url: string, init: RequestInit) => {
      posts.push({ url, form: new URLSearchParams(init.body as string), init });
      if (flow.token) return flow.token();
      const payload = idClaims(options.issuerUrl, { nonce: sent.searchParams.get('nonce'), ...flow.claims });
      return Response.json({ access_token: 'ya29.opaque', id_token: await (flow.signWith ?? rsa).sign(flow.header ?? {}, payload), expires_in: 3599 });
    }) as unknown as typeof fetch,
    ...flow.options,
  };
  const app = new Hono();
  app.route('/auth/google', createOidcSignInRoutes(options));
  const login = await app.request(`/auth/google/login${flow.returnTo === undefined ? '' : `?${new URLSearchParams({ return_to: flow.returnTo })}`}`);
  sent = new URL(login.headers.get('location')!);
  const request = { state: sent.searchParams.get('state')!, cookie: login.headers.getSetCookie()[0]!.split(';')[0]!, query: new URLSearchParams({ code: 'code-1' }) };
  request.query.set('state', request.state);
  flow.callback?.(request);
  const callback = () => app.request(`/auth/google/callback?${request.query}`, { headers: { cookie: request.cookie } });
  return { app, login, sent, posts, request, callback, answer: await callback() };
}

/** The session cookie an answer sets, or undefined. */
const sessionOf = (answer: Response) => answer.headers.getSetCookie().find(cookie => cookie.startsWith('__Host-session='));

describe('oidc sign-in into built-in sessions', () => {
  it('signs a Workspace user in to a session of the identity service', async () => {
    const { ada, service, identity, issued } = await builtInUsers();
    const { login, sent, posts, answer } = await signIn(identity, { returnTo: '/reports?tab=1' });
    expect(login.status).toBe(302);
    expect(login.headers.get('cache-control')).toBe('no-store');
    expect(login.headers.getSetCookie()[0]).toMatch(/^oidc_session_tx=v1\..*HttpOnly; Secure; SameSite=Lax$/u);
    expect(sent.origin + sent.pathname).toBe('https://signin.example.net/o/authorize');
    expect(sent.searchParams.get('scope')).toBe('openid email profile');
    expect(sent.searchParams.get('code_challenge_method')).toBe('S256');

    expect(posts.length).toBe(1);
    expect(posts[0]!.url).toBe('https://tokens.example.net/token');
    expect(posts[0]!.init.redirect).toBe('manual');
    expect(await pkceChallengeS256(posts[0]!.form.get('code_verifier')!)).toBe(sent.searchParams.get('code_challenge')!);
    expect(posts[0]!.form.get('redirect_uri')).toBe('https://app.example.com/auth/google/callback');

    expect(answer.status).toBe(302);
    expect(answer.headers.get('location')).toBe('/reports?tab=1');
    expect(answer.headers.get('cache-control')).toBe('no-store');
    expect(answer.headers.getSetCookie().some(cookie => cookie.startsWith('oidc_session_tx=;'))).toBe(true);
    expect(issued).toEqual([{ userId: ada, transport: 'cookie' }]);
    const cookie = sessionOf(answer)!;
    expect(cookie).toContain('HttpOnly; Secure; SameSite=Lax');
    const caller = await service.authenticate({ method: 'GET', host: 'app.example.com', headers: new Headers({ cookie: cookie.split(';')[0]! }) });
    expect(caller.id).toBe(ada);
  });

  it("takes Google's iss without its scheme with the preset alone", async () => {
    const { identity } = await builtInUsers();
    const claims = { iss: 'accounts.google.com' };
    let seen = '';
    const options = { resolveUser: async (c: { iss: string; email: string }) => ((seen = c.iss), identity.userOfLogin!(c.email)) };
    expect((await signIn(identity, { claims, options })).answer.status).toBe(302);
    expect(seen).toBe(GOOGLE);
    expect((await signIn(identity, { claims, options: { issuerAliases: [] } })).answer.status).toBe(401);
    expect((await signIn(identity, { claims: { iss: 'login.example.com' }, options: { issuerUrl: ISSUER, issuerAliases: [], allowedDomains: undefined } })).answer.status).toBe(401);
  });

  it('refuses an ID token that does not verify', async () => {
    const { identity, issued } = await builtInUsers();
    const hmac: Key = { jwk: rsa.jwk, sign: async (_, payload) => `${segment({ alg: 'HS256', kid: 'rsa-1', typ: 'JWT' })}.${segment(payload)}.AAAA` };
    const none: Key = { jwk: rsa.jwk, sign: async (_, payload) => `${segment({ alg: 'none', kid: 'rsa-1', typ: 'JWT' })}.${segment(payload)}.` };
    const flows: Record<string, Flow> = {
      'another nonce': { claims: { nonce: 'other' } },
      'no nonce': { claims: { nonce: undefined } },
      'another issuer': { claims: { iss: ISSUER } },
      'another audience': { claims: { aud: 'other' } },
      'several audiences without azp': { claims: { aud: [CLIENT_ID, 'other'], azp: undefined } },
      'several audiences and another azp': { claims: { aud: [CLIENT_ID, 'other'], azp: 'other' } },
      'one audience and another azp': { claims: { azp: 'other' } },
      expired: { claims: { exp: NOW_SEC - 120 } },
      'no exp': { claims: { exp: undefined } },
      'no iat': { claims: { iat: undefined } },
      'iat to come': { claims: { iat: NOW_SEC + 600 } },
      'nbf to come': { claims: { nbf: NOW_SEC + 600 } },
      'an access token': { header: { typ: 'at+jwt' } },
      'an algorithm not accepted': { signWith: ec },
      hmac: { signWith: hmac },
      none: { signWith: none },
      'no ID token': { token: () => Response.json({ access_token: 'ya29.opaque' }) },
      'a refused code': { token: () => Response.json({ error: 'invalid_grant' }, { status: 400 }) },
      'a redirecting token endpoint': { token: () => new Response(null, { status: 307, headers: { location: 'https://elsewhere.example' } }) },
    };
    for (const [name, flow] of Object.entries(flows)) {
      const { answer } = await signIn(identity, flow);
      expect([name, answer.status, sessionOf(answer)]).toEqual([name, 401, undefined]);
      expect(await answer.json()).toEqual({ error: 'authentication_failed', error_description: "The identity provider's answer did not verify" });
    }
    expect(issued).toEqual([]);
    const several = await signIn(identity, { claims: { aud: [CLIENT_ID, 'other'] } });
    expect(several.answer.status).toBe(302);
  });

  it('refuses a missing, wrong, replayed or expired state before it exchanges the code', async () => {
    const { identity, issued } = await builtInUsers();
    const other = await new OidcSessionCipher('another-secret-of-32-characters-long').seal({ state: 's' });
    const flows: Record<string, Flow> = {
      'no state': { callback: r => r.query.delete('state') },
      'another state': { callback: r => r.query.set('state', 'other') },
      'no cookie': { callback: r => (r.cookie = 'x=1') },
      'a cookie sealed with another secret': { callback: r => (r.cookie = `oidc_session_tx=${other}`) },
      'no code': { callback: r => r.query.delete('code') },
      "the issuer's error": { callback: r => r.query.set('error', 'access_denied') },
    };
    for (const [name, flow] of Object.entries(flows)) {
      const { answer, posts } = await signIn(identity, flow);
      expect([name, answer.status, posts.length]).toEqual([name, 400, 0]);
      expect(answer.headers.getSetCookie().some(cookie => cookie.startsWith('oidc_session_tx=;'))).toBe(true);
    }
    const now = { value: NOW };
    expect((await signIn(identity, { now, callback: () => (now.value += 601_000) })).answer.status).toBe(400);
    expect(issued).toEqual([]);

    // A browser drops the transaction cookie with the first answer, so the same URL again has none.
    const { app, answer, request } = await signIn(identity);
    expect(answer.status).toBe(302);
    expect((await app.request(`/auth/google/callback?${request.query}`)).status).toBe(400);
  });

  it('holds a transaction to the issuer it began at', async () => {
    const { identity } = await builtInUsers();
    const options = { issuerUrl: ISSUER, sessionSecret: SESSION_SECRET };
    const elsewhere = await signIn(identity, { options: { ...options, allowedDomains: undefined } });
    const { answer, posts } = await signIn(identity, {
      callback: r => {
        r.cookie = elsewhere.request.cookie;
        r.query.set('state', elsewhere.request.state);
      },
    });
    expect([answer.status, posts.length]).toEqual([400, 0]);
  });

  it('refuses an address that is not verified, and an account of another domain', async () => {
    const { identity, issued } = await builtInUsers();
    const anyIssuer = { issuerUrl: ISSUER };
    const flows: Record<string, Flow> = {
      unverified: { claims: { email_verified: false } },
      'verified as text': { claims: { email_verified: 'true' } },
      'nothing said': { claims: { email_verified: undefined } },
      'no address': { claims: { email: undefined } },
      'no address in it': { claims: { email: 'ada' } },
      'no hd': { claims: { hd: undefined } },
      'another hd': { claims: { hd: 'other.test' } },
      'a subdomain in hd': { claims: { hd: 'sub.acme.test' } },
      "another issuer's hd": { options: anyIssuer, claims: { email: 'ada@other.test' } },
      "another issuer's subdomain": { options: anyIssuer, claims: { email: 'ada@acme.test.other.test' } },
    };
    for (const [name, flow] of Object.entries(flows)) {
      const { answer } = await signIn(identity, flow);
      expect([name, answer.status, sessionOf(answer)]).toEqual([name, 403, undefined]);
    }
    expect(issued).toEqual([]);
    expect((await signIn(identity, { claims: { hd: 'ACME.test' } })).answer.status).toBe(302);
    expect((await signIn(identity, { options: anyIssuer, claims: { hd: undefined } })).answer.status).toBe(302);
  });

  it('answers 403 for an unknown, a disabled and a pending user, and creates nobody', async () => {
    const { identity, store, disabled, issued } = await builtInUsers();
    const users = (await store.listUsers()).length;
    for (const email of ['nobody@acme.test', 'gone@acme.test', 'waits@acme.test']) {
      const { answer } = await signIn(identity, { claims: { email } });
      expect([email, answer.status, sessionOf(answer)]).toEqual([email, 403, undefined]);
      expect(await answer.json()).toEqual({ error: 'access_denied', error_description: 'The account may not sign in here' });
    }
    expect(issued).toEqual([]);
    for (const resolveUser of [() => null, () => '', () => disabled, () => '00000000-0000-4000-8000-000000000000', () => Promise.reject(forbidden())]) {
      expect((await signIn(identity, { options: { resolveUser } })).answer.status).toBe(403);
    }
    expect((await store.listUsers()).length).toBe(users);
    const failing = () => Promise.reject(new HttpProblem(500, 'the database is away'));
    expect((await signIn(identity, { options: { resolveUser: failing } })).answer.status).toBe(500);
  });

  it('sends a refused browser to refusalReturnTo with why, and starts no session', async () => {
    const { identity, issued } = await builtInUsers();
    const refusalReturnTo = '/sign-in';
    const flows: readonly (readonly [string, Flow])[] = [
      ['signin_error=invalid_request', { callback: r => r.query.delete('state') }],
      ['signin_error=invalid_state', { callback: r => r.query.set('state', 'other') }],
      ['signin_error=authorization_failed', { callback: r => r.query.set('error', 'access_denied') }],
      ['signin_error=authentication_failed', { claims: { nonce: 'other' } }],
      ['signin_error=access_denied&signin_reason=no_email', { claims: { email: undefined } }],
      ['signin_error=access_denied&signin_reason=email_not_verified', { claims: { email_verified: false } }],
      ['signin_error=access_denied&signin_reason=domain_not_allowed', { claims: { hd: 'other.test' } }],
      ['signin_error=access_denied&signin_reason=no_user', { claims: { email: 'nobody@acme.test' } }],
      ['signin_error=access_denied&signin_reason=disabled', { claims: { email: 'gone@acme.test' } }],
      ['signin_error=access_denied&signin_reason=pending_approval', { claims: { email: 'waits@acme.test' } }],
      ['signin_error=access_denied&signin_reason=no_user', { options: { resolveUser: () => Promise.reject(forbidden()) } }],
      ['signin_error=access_denied&signin_reason=no_user', { options: { resolveUser: () => '00000000-0000-4000-8000-000000000000' } }],
    ];
    for (const [query, flow] of flows) {
      const { answer } = await signIn(identity, { ...flow, options: { ...flow.options, refusalReturnTo } });
      expect([query, answer.status, answer.headers.get('location')]).toEqual([query, 302, `/sign-in?${query}`]);
      expect(answer.headers.get('cache-control')).toBe('no-store');
      expect(answer.headers.getSetCookie().some(cookie => cookie.startsWith('oidc_session_tx=;'))).toBe(true);
      expect(sessionOf(answer)).toBeUndefined();
    }
    expect(issued).toEqual([]);
    expect((await signIn(identity, { returnTo: '/reports', options: { refusalReturnTo } })).answer.headers.get('location')).toBe('/reports');
    const failing = () => Promise.reject(new HttpProblem(500, 'the database is away'));
    expect((await signIn(identity, { options: { resolveUser: failing, refusalReturnTo } })).answer.status).toBe(500);
  });

  it("puts a refusal's parameters in the query the page of refusalReturnTo reads", async () => {
    const { identity } = await builtInUsers();
    for (const [refusalReturnTo, location] of [
      ['/', '/?signin_error=invalid_state'],
      ['/app?lang=en', '/app?lang=en&signin_error=invalid_state'],
      ['/#/sign-in', '/#/sign-in?signin_error=invalid_state'],
      ['/?lang=en#/sign-in?tab=1', '/?lang=en#/sign-in?tab=1&signin_error=invalid_state'],
      ['/#!/sign-in', '/#!/sign-in?signin_error=invalid_state'],
      ['/app#sign-in', '/app?signin_error=invalid_state#sign-in'],
    ] as const) {
      const { answer } = await signIn(identity, { callback: r => r.query.set('state', 'other'), options: { refusalReturnTo } });
      expect(answer.headers.get('location')).toBe(location);
    }
  });

  it('lets resolveUser create the user, without allowedDomains too', async () => {
    const { identity, store, service } = await builtInUsers();
    const resolveUser: OidcSignInRoutesOptions['resolveUser'] = async claims =>
      (await store.createUser({ login: claims.email, name: claims.name ?? '', passwordHash: '', at: new Date(NOW) })).id;
    const { answer } = await signIn(identity, { claims: { email: 'new@else.test', hd: undefined }, options: { resolveUser, allowedDomains: undefined } });
    expect(answer.status).toBe(302);
    const cookie = sessionOf(answer)!.split(';')[0]!;
    const caller = await service.authenticate({ method: 'GET', host: 'app.example.com', headers: new Headers({ cookie }) });
    expect(caller.login).toBe('new@else.test');
  });

  it('keeps return_to on this origin', async () => {
    const { identity } = await builtInUsers();
    const elsewhere = ['https://evil.example', '//evil.example', '/\\evil.example', '/\t/evil.example', '/\n/evil.example', 'javascript:alert(1)', 'reports', ''];
    for (const returnTo of elsewhere) {
      const { answer } = await signIn(identity, { returnTo });
      expect([returnTo, answer.status, answer.headers.get('location')]).toEqual([returnTo, 302, '/']);
    }
    expect((await signIn(identity, { returnTo: '//evil.example', options: { defaultReturnTo: '/home' } })).answer.headers.get('location')).toBe('/home');
  });

  it('answers 503 while the issuer cannot be read', async () => {
    const { identity } = await builtInUsers();
    const options = { ...GOOGLE_OPTIONS, sessionSecret: SESSION_SECRET, identity, fetchKeys: () => Promise.reject(new Error('away')) };
    for (const extra of [{}, { refusalReturnTo: '/sign-in' }]) {
      expect((await createOidcSignInRoutes({ ...options, ...extra }).request('/login')).status).toBe(503);
    }
  });

  it('refuses to build without what it needs', async () => {
    const { identity } = await builtInUsers();
    const base: OidcSignInRoutesOptions = { ...GOOGLE_OPTIONS, sessionSecret: SESSION_SECRET, identity };
    const build = (extra: Partial<OidcSignInRoutesOptions>) => () => createOidcSignInRoutes({ ...base, ...extra });
    expect(build({})).not.toThrow();
    expect(build({ allowedDomains: undefined })).toThrow('anyone can have a Google account');
    expect(build({ allowedDomains: undefined, issuerUrl: `${GOOGLE}/` })).toThrow('anyone can have a Google account');
    expect(build({ allowedDomains: undefined, resolveUser: () => null })).not.toThrow();
    expect(build({ allowedDomains: [] })).toThrow('allowedDomains');
    expect(build({ allowedDomains: [], resolveUser: () => null })).toThrow('allowedDomains');
    expect(build({ allowedDomains: ['@acme.test'] })).toThrow('no domain');
    expect(build({ allowedDomains: [''] })).toThrow('no domain');
    for (const refusalReturnTo of ['', 'sign-in', 'https://evil.example', '//evil.example', '/\\evil.example']) {
      expect(build({ refusalReturnTo })).toThrow('refusalReturnTo');
    }
    expect(build({ refusalReturnTo: '/#/sign-in' })).not.toThrow();
    expect(build({ sessionSecret: undefined })).toThrow('sessionSecret');
    expect(build({ sessionSecret: 'short' })).toThrow('16 characters');
    expect(build({ redirectUri: undefined })).toThrow('redirectUri');
    expect(build({ redirectUri: 'http://app.example.com/callback' })).toThrow('redirectUri');
    expect(build({ redirectUri: 'http://localhost:3000/callback' })).not.toThrow();
    expect(build({ issuerUrl: 'http://login.example.com', discovery: false })).toThrow('issuerUrl');
    expect(build({ identity: { issueSession: identity.issueSession, sessionCookie: identity.sessionCookie } })).toThrow('resolveUser');
  });
});
