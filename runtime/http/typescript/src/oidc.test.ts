import { describe, expect, it } from 'bun:test';
import { readFileSync } from 'node:fs';
import { Hono } from 'hono';
import {
  base64UrlEncode,
  createOidcAuthenticator,
  createOidcAuthRoutes,
  extractOidcAccessToken,
  OidcSessionCipher,
  OidcTokenVerifier,
  pkceChallengeS256,
  sanitizeReturnTo,
} from './oidc.js';
import type { PublicJwk } from './serviceauth.js';
import type { RequestContext } from './operation.js';

const ISSUER = 'https://auth.example.com/oauth';
const CLIENT_ID = 'pa_prospect_tracker';
const CLIENT_SECRET = 'pcs_test_secret_1234567890';
const REDIRECT_URI = 'https://app.acme.internal/auth/callback';
const SESSION_SECRET = 'super-secret-session-key-at-least-32-chars';

interface SigningKey {
  readonly kid: string;
  readonly privateKey: CryptoKey;
  readonly publicJwk: PublicJwk;
}

async function generateEs256Key(kid = 'kid-1'): Promise<SigningKey> {
  const pair = (await crypto.subtle.generateKey({ name: 'ECDSA', namedCurve: 'P-256' }, true, ['sign', 'verify'])) as CryptoKeyPair;
  const pub = (await crypto.subtle.exportKey('jwk', pair.publicKey)) as JsonWebKey;
  const publicJwk: PublicJwk = {
    kty: 'EC',
    crv: 'P-256',
    kid,
    use: 'sig',
    alg: 'ES256',
    x: pub.x,
    y: pub.y,
  };
  return { kid, privateKey: pair.privateKey, publicJwk };
}

async function signJwt(
  key: SigningKey,
  header: Record<string, unknown>,
  payload: Record<string, unknown>
): Promise<string> {
  const enc = new TextEncoder();
  const h = base64UrlEncode(enc.encode(JSON.stringify({ alg: 'ES256', kid: key.kid, ...header })));
  const p = base64UrlEncode(enc.encode(JSON.stringify(payload)));
  const sig = new Uint8Array(
    await crypto.subtle.sign({ name: 'ECDSA', hash: 'SHA-256' }, key.privateKey, enc.encode(`${h}.${p}`))
  );
  return `${h}.${p}.${base64UrlEncode(sig)}`;
}

function makeRequestContext(headers: Record<string, string>, bearerToken?: string): RequestContext {
  return {
    requestId: 'req-1',
    headers: new Headers(headers),
    bearerToken,
  };
}

function extractSetCookies(res: Response): string[] {
  const getSetCookie = (res.headers as unknown as { getSetCookie?: () => string[] }).getSetCookie;
  if (typeof getSetCookie === 'function') return getSetCookie.call(res.headers);
  const single = res.headers.get('set-cookie');
  return single ? [single] : [];
}

function cookiePair(setCookies: string[], name: string): string {
  for (const header of setCookies) {
    const first = header.split(';')[0] ?? '';
    if (first.startsWith(`${name}=`)) return first;
  }
  throw new Error(`missing Set-Cookie ${name} in ${JSON.stringify(setCookies)}`);
}

describe('oidc', () => {
  it('verifies valid ES256 access tokens and maps roles, permissions, and grant to Principal', async () => {
    const key = await generateEs256Key('k1');
    const nowSec = Math.floor(Date.now() / 1000);
    const token = await signJwt(
      key,
      { typ: 'at+jwt' },
      {
        iss: ISSUER,
        sub: 'user-123',
        aud: CLIENT_ID,
        iat: nowSec,
        exp: nowSec + 600,
        workspace_id: 'ws-1',
        workspace_slug: 'acme',
        roles: ['Workspace Admin', 'Sales'],
        permissions: ['tenant.data.catalog'],
        scope: 'openid profile email perceptions:read',
        grant: 'grant-999',
        client_id: CLIENT_ID,
        email: 'alice@acme.test',
        name: 'Alice',
      }
    );

    const auth = createOidcAuthenticator({
      issuerUrl: ISSUER,
      clientId: CLIENT_ID,
      allowedWorkspaces: ['acme'],
      rolePermissionPrefix: 'role:',
      staticKeys: [key.publicJwk],
    });

    const principal = await auth(makeRequestContext({ authorization: `Bearer ${token}` }, token));
    expect(principal).not.toBeNull();
    expect(principal!.subject).toBe('user-123');
    expect(principal!.kind).toBe('user');
    expect(principal!.permissions).toEqual(['tenant.data.catalog', 'role:Workspace Admin', 'role:Sales']);
    expect(principal!.credential).toEqual({ kind: 'oauth', id: 'grant-999' });
    expect(principal!.claims?.workspace_slug).toBe('acme');
  });

  it('rejects wrong issuer, audience, typ, expired token, and disallowed workspace', async () => {
    const key = await generateEs256Key('k1');
    const nowSec = Math.floor(Date.now() / 1000);
    const base = {
      iss: ISSUER,
      sub: 'user-1',
      aud: CLIENT_ID,
      iat: nowSec,
      exp: nowSec + 600,
      workspace_slug: 'acme',
    };
    const verifier = new OidcTokenVerifier({
      issuerUrl: ISSUER,
      clientId: CLIENT_ID,
      allowedWorkspaces: ['acme'],
      leewaySeconds: 10,
      staticKeys: [key.publicJwk],
    });

    const wrongTyp = await signJwt(key, { typ: 'JWT' }, base);
    await expect(verifier.verifyAccessToken(wrongTyp)).rejects.toThrow();

    const wrongIss = await signJwt(key, { typ: 'at+jwt' }, { ...base, iss: 'https://other.example.com' });
    await expect(verifier.verifyAccessToken(wrongIss)).rejects.toThrow();

    const wrongAud = await signJwt(key, { typ: 'at+jwt' }, { ...base, aud: 'https://other.example.com/api' });
    await expect(verifier.verifyAccessToken(wrongAud)).rejects.toThrow();

    const expired = await signJwt(key, { typ: 'at+jwt' }, { ...base, exp: nowSec - 120 });
    await expect(verifier.verifyAccessToken(expired)).rejects.toThrow();

    const wrongWs = await signJwt(key, { typ: 'at+jwt' }, { ...base, workspace_slug: 'other' });
    await expect(verifier.verifyAccessToken(wrongWs)).rejects.toMatchObject({ status: 403 });
  });

  it('caches JWKS and refetches on unknown kid', async () => {
    const key1 = await generateEs256Key('k1');
    const key2 = await generateEs256Key('k2');
    let clock = 1_700_000_000_000;
    let fetches = 0;
    let activeKeys: PublicJwk[] = [key1.publicJwk];

    const verifier = new OidcTokenVerifier({
      issuerUrl: ISSUER,
      clientId: CLIENT_ID,
      now: () => clock,
      fetchKeys: async () => {
        fetches++;
        return { keys: activeKeys };
      },
    });

    const nowSec = Math.floor(clock / 1000);
    const t1 = await signJwt(key1, { typ: 'at+jwt' }, { iss: ISSUER, sub: 'u1', aud: CLIENT_ID, exp: nowSec + 600 });
    await verifier.verifyAccessToken(t1);
    await verifier.verifyAccessToken(t1);
    expect(fetches).toBe(1);

    // Rotate key after min refetch interval (60s).
    clock += 65_000;
    activeKeys = [key1.publicJwk, key2.publicJwk];
    const t2 = await signJwt(key2, { typ: 'at+jwt' }, { iss: ISSUER, sub: 'u1', aud: CLIENT_ID, exp: nowSec + 600 });
    const claims = await verifier.verifyAccessToken(t2);
    expect(claims.sub).toBe('u1');
    expect(fetches).toBe(2);
  });

  it('matches Rust on JWKS outages, the refresh boundary and replacing rotated keys', async () => {
    // Seconds from the epoch. A null response simulates a failed request.
    const steps: { at: number; served: number | null; token: number; status: number; fetches: number }[] =
      JSON.parse(readFileSync(new URL('../../testdata/oidc_jwks_parity.json', import.meta.url), 'utf8'));
    const keys = await Promise.all([generateEs256Key('first'), generateEs256Key('second')]);
    const tokens = await Promise.all(keys.map(key => signJwt(key, { typ: 'at+jwt' }, {
      iss: ISSUER, sub: 'user', aud: CLIENT_ID, exp: 7200,
    })));
    let now = 0;
    let served: number | null = null;
    let fetches = 0;
    const verifier = new OidcTokenVerifier({
      issuerUrl: ISSUER,
      clientId: CLIENT_ID,
      now: () => now,
      fetchKeys: async () => {
        fetches++;
        if (served === null) throw new Error('issuer unavailable');
        return { keys: [keys[served]!.publicJwk] };
      },
    });
    for (const step of steps) {
      now = step.at * 1000;
      served = step.served;
      const status = await verifier.verifyAccessToken(tokens[step.token]!).then(() => 200, error => error.status);
      expect({ at: step.at, status, fetches }).toEqual({ at: step.at, status: step.status, fetches: step.fetches });
    }
  });

  it('seals and opens AES-256-GCM session cookies and rejects tampering', async () => {
    const cipher = new OidcSessionCipher(SESSION_SECRET);
    const sealed = await cipher.seal({ accessToken: 'tok-1', expiresAt: 12345 });
    expect(sealed.startsWith('v1.')).toBe(true);
    expect(await cipher.open<{ accessToken: string }>(sealed)).toEqual({ accessToken: 'tok-1', expiresAt: 12345 });
    expect(await cipher.open(`${sealed}tampered`)).toBeNull();

    const other = new OidcSessionCipher('different-secret-value-at-least-32-chars');
    expect(await other.open(sealed)).toBeNull();
  });

  it('sanitizes returnTo paths against open redirects', () => {
    expect(sanitizeReturnTo('/dashboard?tab=1')).toBe('/dashboard?tab=1');
    expect(sanitizeReturnTo('https://evil.example/phish')).toBe('/');
    expect(sanitizeReturnTo('//evil.example/phish')).toBe('/');
    expect(sanitizeReturnTo('/\\evil.example')).toBe('/');
    for (const raw of ['/a\tb', '/a\nb', '/a\rb', '/a\u007fb']) expect(sanitizeReturnTo(raw, '/home')).toBe('/home');
  });

  it('runs complete Hono BFF flow: login -> callback -> me -> cookie auth -> refresh -> logout', async () => {
    const key = await generateEs256Key('k-bff');
    let clock = 1_700_000_000_000;
    let revokedTokens: string[] = [];
    let expectedChallenge = '';
    let issuedNonce = '';

    const mockFetch = (async (input: string | URL | Request, init?: RequestInit) => {
      const url = typeof input === 'string' ? input : input instanceof URL ? input.toString() : input.url;
      const bodyStr = typeof init?.body === 'string' ? init.body : '';
      const params = new URLSearchParams(bodyStr);

      if (url === `${ISSUER}/token`) {
        const authHeader = new Headers(init?.headers).get('authorization');
        expect(authHeader).toStartWith('Basic ');
        const grantType = params.get('grant_type');
        const nowSec = Math.floor(clock / 1000);

        if (grantType === 'authorization_code') {
          const verifier = params.get('code_verifier') ?? '';
          expect(await pkceChallengeS256(verifier)).toBe(expectedChallenge);
          const accessToken = await signJwt(
            key,
            { typ: 'at+jwt' },
            {
              iss: ISSUER,
              sub: 'user-42',
              aud: CLIENT_ID,
              iat: nowSec,
              exp: nowSec + 300,
              workspace_id: 'ws-acme',
              workspace_slug: 'acme',
              roles: ['Member'],
              permissions: ['tenant.data.catalog'],
              email: 'bob@acme.test',
              name: 'Bob',
              grant: 'grant-42',
            }
          );
          const idToken = await signJwt(
            key,
            { typ: 'JWT' },
            {
              iss: ISSUER,
              sub: 'user-42',
              aud: CLIENT_ID,
              iat: nowSec,
              exp: nowSec + 300,
              nonce: issuedNonce,
              email: 'bob@acme.test',
              name: 'Bob',
            }
          );
          return new Response(
            JSON.stringify({ access_token: accessToken, id_token: idToken, refresh_token: 'prt_1', expires_in: 300 }),
            { status: 200, headers: { 'content-type': 'application/json' } }
          );
        }

        if (grantType === 'refresh_token') {
          expect(params.get('refresh_token')).toBe('prt_1');
          const refreshedAccess = await signJwt(
            key,
            { typ: 'at+jwt' },
            {
              iss: ISSUER,
              sub: 'user-42',
              aud: CLIENT_ID,
              iat: nowSec,
              exp: nowSec + 600,
              workspace_id: 'ws-acme',
              workspace_slug: 'acme',
              roles: ['Workspace Admin'],
              permissions: ['tenant.data.catalog'],
              email: 'bob@acme.test',
              name: 'Bob',
              grant: 'grant-42',
            }
          );
          return new Response(
            JSON.stringify({ access_token: refreshedAccess, refresh_token: 'prt_2', expires_in: 600 }),
            { status: 200, headers: { 'content-type': 'application/json' } }
          );
        }
      }

      if (url === `${ISSUER}/revoke`) {
        revokedTokens.push(params.get('token') ?? '');
        return new Response('', { status: 200 });
      }
      return new Response('not found', { status: 404 });
    }) as typeof globalThis.fetch;

    const opts = {
      issuerUrl: ISSUER,
      clientId: CLIENT_ID,
      clientSecret: CLIENT_SECRET,
      redirectUri: REDIRECT_URI,
      sessionSecret: SESSION_SECRET,
      scopes: ['openid', 'profile', 'email', 'perceptions:read'],
      staticKeys: [key.publicJwk],
      fetch: mockFetch,
      now: () => clock,
    };

    const app = new Hono();
    app.route('/auth', createOidcAuthRoutes(opts));

    // 1. /auth/login redirects to issuer /authorize with PKCE S256 + state + nonce.
    const loginRes = await app.request('https://app.acme.internal/auth/login?return_to=/prospects');
    expect(loginRes.status).toBe(302);
    const authUrl = new URL(loginRes.headers.get('location')!);
    expect(authUrl.origin + authUrl.pathname).toBe(`${ISSUER}/authorize`);
    expect(authUrl.searchParams.get('client_id')).toBe(CLIENT_ID);
    expect(authUrl.searchParams.get('code_challenge_method')).toBe('S256');
    expectedChallenge = authUrl.searchParams.get('code_challenge')!;
    issuedNonce = authUrl.searchParams.get('nonce')!;
    const state = authUrl.searchParams.get('state')!;
    const txCookie = cookiePair(extractSetCookies(loginRes), 'oidc_session_tx');

    // 2. /auth/callback exchanges code, verifies id_token nonce, and sets encrypted session cookie.
    const cbRes = await app.request(`https://app.acme.internal/auth/callback?code=code-abc&state=${state}`, {
      headers: { cookie: txCookie },
    });
    expect(cbRes.status).toBe(302);
    expect(cbRes.headers.get('location')).toBe('https://app.acme.internal/prospects');
    const sessionCookie = cookiePair(extractSetCookies(cbRes), 'oidc_session');

    // 3. /auth/me returns verified user profile.
    const meRes = await app.request('https://app.acme.internal/auth/me', { headers: { cookie: sessionCookie } });
    expect(meRes.status).toBe(200);
    const meBody = (await meRes.json()) as { authenticated: boolean; user: { sub: string; roles: string[] } };
    expect(meBody.authenticated).toBe(true);
    expect(meBody.user.sub).toBe('user-42');
    expect(meBody.user.roles).toEqual(['Member']);

    // 4. Authenticator accepts encrypted session cookie and extractOidcAccessToken recovers the JWT.
    const authenticator = createOidcAuthenticator(opts);
    const ctx = makeRequestContext({ cookie: sessionCookie });
    const principal = await authenticator(ctx);
    expect(principal?.subject).toBe('user-42');
    expect(principal?.permissions).toContain('Member');
    expect(await extractOidcAccessToken(ctx, { sessionSecret: SESSION_SECRET })).toContain('.');

    // 5. Advance clock past access_token expiry: /auth/me auto-refreshes with prt_1 -> prt_2 and updated roles.
    clock += 400_000;
    const meRefreshed = await app.request('https://app.acme.internal/auth/me', { headers: { cookie: sessionCookie } });
    expect(meRefreshed.status).toBe(200);
    const refreshedBody = (await meRefreshed.json()) as { user: { roles: string[] } };
    expect(refreshedBody.user.roles).toEqual(['Workspace Admin']);
    const sessionCookie2 = cookiePair(extractSetCookies(meRefreshed), 'oidc_session');

    // 6. /auth/logout revokes prt_2 and clears session cookie.
    const logoutRes = await app.request('https://app.acme.internal/auth/logout', {
      method: 'POST',
      headers: { cookie: sessionCookie2 },
    });
    expect(logoutRes.status).toBe(200);
    expect(revokedTokens).toEqual(['prt_2']);
  });
});
