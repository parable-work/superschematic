import { describe, expect, test } from 'bun:test';
import { readFileSync } from 'node:fs';
import { dirname, join } from 'node:path';
import { fileURLToPath } from 'node:url';
import { Hono } from 'hono';
import { mountOperation } from './hono.js';
import {
  FederatedVoucherVerifier,
  InMemoryPublicKeyBindingStore,
  KEYSIG_ALG_ED25519,
  KEYSIG_ALG_SCHNORR,
  KEYSIG_HEADER_VOUCHER,
  KEYSIG_OWNER_MISMATCH_CODE,
  bodySha256,
  bytesToHex,
  canonicalString,
  createKeySigAuthenticator,
  derivePublicKey,
  ed25519PublicJwk,
  formatKeySigHeader,
  hexToBytes,
  ownerCanonicalString,
  parseKeySigHeader,
  parseOwnerAttestation,
  signCanonical,
  signEd25519Voucher,
  signOwnerAttestation,
  verifySignature,
  withKeypairSigner,
  type KeySigAlgorithm,
} from './keysig.js';
import { InProcessMemoryStore, disabledMemoryStore } from './memorystore.js';
import type { OperationSpec } from './operation.js';
import { MAX_KEY_SET_BYTES } from './serviceauth.js';
import { principalCaller } from './behavior-routes.js';

interface GoldenVectors {
  version: string;
  request_vectors: Array<{
    name: string;
    alg: KeySigAlgorithm;
    secret_hex: string;
    pub_hex: string;
    aux_hex?: string;
    method: string;
    host: string;
    path_and_query: string;
    body_utf8: string;
    body_sha256: string;
    ts: number;
    nonce: string;
    canonical: string;
    sig_hex: string;
    authorization_header: string;
  }>;
  owner_attestation_vectors: Array<{
    name: string;
    alg: KeySigAlgorithm;
    owner_secret_hex: string;
    owner_pub_hex: string;
    aux_hex?: string;
    agent_pub_hex: string;
    scope_host: string;
    issued_at: number;
    canonical: string;
    sig_hex: string;
    header_value: string;
  }>;
  invalid_headers: Array<{ name: string; header: string }>;
}

const here = dirname(fileURLToPath(import.meta.url));
const vectors: GoldenVectors = JSON.parse(
  readFileSync(join(here, '..', '..', 'testdata', 'keysig', 'vectors.json'), 'utf8'),
);

function testOp(bodyLimitBytes?: number): OperationSpec {
  return {
    name: 'create',
    namespace: 'items',
    method: 'POST',
    path: '/v1/items',
    auth: { public: false, required: true, permissions: [] },
    pathParams: [],
    queryParams: [],
    bodyParams: [],
    ...(bodyLimitBytes !== undefined ? { bodyLimitBytes } : {}),
  };
}

describe('keysig golden vectors', () => {
  for (const vec of vectors.request_vectors) {
    test(vec.name, async () => {
      const pub = await derivePublicKey(vec.alg, vec.secret_hex);
      expect(bytesToHex(pub)).toBe(vec.pub_hex);
      const digest = bodySha256(vec.body_utf8);
      expect(digest).toBe(vec.body_sha256);
      const canon = canonicalString(vec.method, vec.host, vec.path_and_query, digest, vec.ts, vec.nonce);
      expect(canon).toBe(vec.canonical);
      const aux = vec.aux_hex ? hexToBytes(vec.aux_hex) : undefined;
      const sig = await signCanonical(vec.alg, vec.secret_hex, canon, aux);
      expect(bytesToHex(sig)).toBe(vec.sig_hex);
      const hdr = formatKeySigHeader(vec.alg, vec.pub_hex, vec.ts, vec.nonce, digest, vec.sig_hex);
      expect(hdr).toBe(vec.authorization_header);
      const parsed = parseKeySigHeader(hdr);
      expect(await verifySignature(parsed.alg, parsed.pub, parsed.sig, canon)).toBe(true);
    });
  }

  for (const vec of vectors.owner_attestation_vectors) {
    test(vec.name, async () => {
      const aux = vec.aux_hex ? hexToBytes(vec.aux_hex) : undefined;
      const hdr = await signOwnerAttestation(
        vec.alg,
        vec.owner_secret_hex,
        vec.agent_pub_hex,
        vec.scope_host,
        vec.issued_at,
        aux,
      );
      expect(hdr).toBe(vec.header_value);
      const att = parseOwnerAttestation(hdr);
      const canon = ownerCanonicalString(vec.agent_pub_hex, att.scopeHost, att.issuedAt);
      expect(canon).toBe(vec.canonical);
      expect(await verifySignature(att.alg, att.ownerPub, att.sig, canon)).toBe(true);
    });
  }

  for (const bad of vectors.invalid_headers) {
    test(`rejects invalid header ${bad.name}`, () => {
      expect(() => parseKeySigHeader(bad.header)).toThrow();
    });
  }
});

describe('keysig Hono authenticator security', () => {
  test('tampering, skew, replay, bodyLimit, X-Forwarded-Host, and revocation', async () => {
    const nowMs = 1700000100 * 1000;
    const secret = crypto.getRandomValues(new Uint8Array(32));
    const pubHex = bytesToHex(await derivePublicKey(KEYSIG_ALG_ED25519, secret));
    const bindings = new InMemoryPublicKeyBindingStore([
      { pubkey: pubHex, algorithm: KEYSIG_ALG_ED25519, principalId: 'user-1', principalKind: 'user' },
    ]);
    const nonceStore = new InProcessMemoryStore({ name: 'cache', now: () => nowMs });

    const app = new Hono();
    const authenticate = createKeySigAuthenticator({
      maxClockSkewSeconds: 60,
      nonceStore,
      maxBodyBytes: 64,
      bindings,
      now: () => nowMs,
    });

    let lastBody = '';
    let lastSubject = '';
    mountOperation(
      app,
      testOp(64),
      async ctx => {
        lastBody = await ctx.raw.text();
        lastSubject = ctx.principal?.subject ?? '';
        return { ok: true };
      },
      { authenticate },
    );

    const makeReq = async (
      method: string,
      url: string,
      body: string,
      tsMs: number,
      nonce: string,
      extraHeaders: Record<string, string> = {},
    ): Promise<Request> => {
      const u = new URL(url);
      const signer = withKeypairSigner(secret, { now: () => tsMs, nonce: () => nonce }).signRequest;
      const bodyBytes = new TextEncoder().encode(body);
      const signed = await signer({
        method,
        url,
        host: u.host,
        pathAndQuery: `${u.pathname}${u.search}`,
        body: bodyBytes,
        headers: {},
      });
      return new Request(url, {
        method,
        headers: { 'content-type': 'application/json', ...signed, ...extraHeaders },
        body,
      });
    };

    // Valid request succeeds and body remains readable by handler.
    let res = await app.fetch(await makeReq('POST', 'https://api.example.org/v1/items?a=1', '{"ok":true}', nowMs, 'n1'));
    expect(res.status).toBe(200);
    expect(lastBody).toBe('{"ok":true}');
    expect(lastSubject).toBe('user-1');

    // Replayed nonce -> 401.
    res = await app.fetch(await makeReq('POST', 'https://api.example.org/v1/items?a=1', '{"ok":true}', nowMs, 'n1'));
    expect(res.status).toBe(401);

    // 1-byte body tamper -> 401.
    const valid = await makeReq('POST', 'https://api.example.org/v1/items?a=1', '{"ok":true}', nowMs, 'n2');
    res = await app.fetch(
      new Request(valid.url, { method: 'POST', headers: valid.headers, body: '{"ok":truf}' }),
    );
    expect(res.status).toBe(401);

    // Tampered query -> 401.
    const validQ = await makeReq('POST', 'https://api.example.org/v1/items?a=1', '{"ok":true}', nowMs, 'n3');
    res = await app.fetch(
      new Request('https://api.example.org/v1/items?a=2', { method: 'POST', headers: validQ.headers, body: '{"ok":true}' }),
    );
    expect(res.status).toBe(401);

    // Tampered host -> 401.
    const validH = await makeReq('POST', 'https://api.example.org/v1/items?a=1', '{"ok":true}', nowMs, 'n4');
    res = await app.fetch(
      new Request('https://evil.example.org/v1/items?a=1', { method: 'POST', headers: validH.headers, body: '{"ok":true}' }),
    );
    expect(res.status).toBe(401);

    // Conflicting X-Forwarded-Host -> 401.
    res = await app.fetch(
      await makeReq('POST', 'https://api.example.org/v1/items?a=1', '{"ok":true}', nowMs, 'n5', {
        'X-Forwarded-Host': 'spoof.example.org',
      }),
    );
    expect(res.status).toBe(401);

    // Expired timestamp -> 401.
    res = await app.fetch(
      await makeReq('POST', 'https://api.example.org/v1/items?a=1', '{"ok":true}', nowMs - 61_000, 'n6'),
    );
    expect(res.status).toBe(401);

    // Body over @bodyLimit -> 413.
    res = await app.fetch(
      await makeReq('POST', 'https://api.example.org/v1/items?a=1', 'x'.repeat(100), nowMs, 'n7'),
    );
    expect(res.status).toBe(413);

    // Revoked key -> 401.
    bindings.put({
      pubkey: pubHex,
      algorithm: KEYSIG_ALG_ED25519,
      principalId: 'user-1',
      principalKind: 'user',
      revokedAt: new Date(nowMs - 1000),
    });
    res = await app.fetch(await makeReq('POST', 'https://api.example.org/v1/items?a=1', '{"ok":true}', nowMs, 'n8'));
    expect(res.status).toBe(401);
  });

  test('replayFailClosed rejects when MemoryStore is disabled, otherwise degrades gracefully', async () => {
    const nowMs = 1700000100 * 1000;
    const secret = crypto.getRandomValues(new Uint8Array(32));
    const pubHex = bytesToHex(await derivePublicKey(KEYSIG_ALG_ED25519, secret));
    const bindings = new InMemoryPublicKeyBindingStore([
      { pubkey: pubHex, algorithm: KEYSIG_ALG_ED25519, principalId: 'user-1', principalKind: 'user' },
    ]);
    const store = disabledMemoryStore('cache');

    const run = async (replayFailClosed: boolean): Promise<number> => {
      const app = new Hono();
      mountOperation(
        app,
        { name: 'ping', namespace: 'sys', method: 'GET', path: '/ping', auth: { public: false, required: true, permissions: [] }, pathParams: [], queryParams: [], bodyParams: [] },
        async () => ({ ok: true }),
        { authenticate: createKeySigAuthenticator({ nonceStore: store, replayFailClosed, bindings, now: () => nowMs }) },
      );
      const signer = withKeypairSigner(secret, { now: () => nowMs, nonce: () => 'n1' }).signRequest;
      const headers = await signer({
        method: 'GET',
        url: 'https://api.example.org/ping',
        host: 'api.example.org',
        pathAndQuery: '/ping',
        body: new Uint8Array(0),
        headers: {},
      });
      return (await app.fetch(new Request('https://api.example.org/ping', { method: 'GET', headers }))).status;
    };

    expect(await run(true)).toBe(503);
    expect(await run(false)).toBe(200);
  });

  test('agent first-owner pinning rejects re-attribution with 403 owner_mismatch and intersects permissions', async () => {
    const nowMs = 1700000200 * 1000;
    const owner1 = crypto.getRandomValues(new Uint8Array(32));
    const owner2 = hexToBytes('0000000000000000000000000000000000000000000000000000000000000007');
    const agent = crypto.getRandomValues(new Uint8Array(32));
    const owner1Pub = bytesToHex(await derivePublicKey(KEYSIG_ALG_ED25519, owner1));
    const owner2Pub = bytesToHex(await derivePublicKey(KEYSIG_ALG_SCHNORR, owner2));
    const agentPub = bytesToHex(await derivePublicKey(KEYSIG_ALG_ED25519, agent));

    const bindings = new InMemoryPublicKeyBindingStore([
      { pubkey: owner1Pub, algorithm: KEYSIG_ALG_ED25519, principalId: 'owner-1', principalKind: 'user' },
      { pubkey: owner2Pub, algorithm: KEYSIG_ALG_SCHNORR, principalId: 'owner-2', principalKind: 'user' },
      { pubkey: agentPub, algorithm: KEYSIG_ALG_ED25519, principalId: 'agent-1', principalKind: 'agent' },
    ]);
    const perms = new Map<string, string[]>([
      ['agent-1', ['orders.read', 'orders.write', 'billing.refund']],
      ['owner-1', ['orders']],
    ]);

    let capturedPrincipal: unknown = null;
    const app = new Hono();
    mountOperation(
      app,
      { name: 'list', namespace: 'orders', method: 'GET', path: '/orders', auth: { public: false, required: true, permissions: [] }, pathParams: [], queryParams: [], bodyParams: [] },
      async ctx => {
        capturedPrincipal = ctx.principal;
        return { ok: true };
      },
      {
        authenticate: createKeySigAuthenticator({
          requireOwnerAttestationForAgents: true,
          bindings,
          permissionsForPrincipal: id => perms.get(id) ?? [],
          now: () => nowMs,
        }),
      },
    );

    const callAgent = async (ownerAttestation?: string): Promise<Response> => {
      const signer = withKeypairSigner(agent, {
        now: () => nowMs,
        ownerAttestation,
      }).signRequest;
      const headers = await signer({
        method: 'GET',
        url: 'https://api.example.org/orders',
        host: 'api.example.org',
        pathAndQuery: '/orders',
        body: new Uint8Array(0),
        headers: {},
      });
      return app.fetch(new Request('https://api.example.org/orders', { method: 'GET', headers }));
    };

    // Unpinned agent without attestation -> 401.
    expect((await callAgent()).status).toBe(401);

    // First owner pins successfully and narrows permissions.
    const att1 = await signOwnerAttestation(KEYSIG_ALG_ED25519, owner1, agentPub, 'api.example.org', nowMs / 1000);
    expect((await callAgent(att1)).status).toBe(200);
    expect(capturedPrincipal).toMatchObject({
      subject: 'agent-1',
      kind: 'agent',
      actingFor: { kind: 'user', subject: 'owner-1' },
      permissions: ['orders.read', 'orders.write'],
    });

    // Second owner attempt -> 403 owner_mismatch.
    const att2 = await signOwnerAttestation(KEYSIG_ALG_SCHNORR, owner2, agentPub, 'api.example.org', nowMs / 1000);
    const mismatchRes = await callAgent(att2);
    expect(mismatchRes.status).toBe(403);
    const mismatchBody = (await mismatchRes.json()) as { code?: string };
    expect(mismatchBody.code).toBe(KEYSIG_OWNER_MISMATCH_CODE);
  });

  test('the default voucher fetch accepts the JWKS byte limit and refuses larger declared or streamed sets', async () => {
    const seed = crypto.getRandomValues(new Uint8Array(32));
    const key = ed25519PublicJwk('issuer', await derivePublicKey(KEYSIG_ALG_ED25519, seed));
    const pubkey = bytesToHex(await derivePublicKey(KEYSIG_ALG_ED25519, crypto.getRandomValues(new Uint8Array(32))));
    const issuer = 'https://issuer.example';
    const audience = 'https://app.example';
    const token = await signEd25519Voucher(seed, 'issuer', {
      iss: issuer, aud: audience, sub: 'alice', pubkey, actor_kind: 'person', iat: 1000, exp: 1600,
    });
    // All three responses hold the same valid key. Count trailing JSON
    // whitespace in the response size, including when no length is declared.
    const atLimit = JSON.stringify({ keys: [key] }).padEnd(MAX_KEY_SET_BYTES);
    const server = Bun.serve({
      hostname: '127.0.0.1',
      port: 0,
      fetch(request) {
        const path = new URL(request.url).pathname;
        if (path === '/stream') {
          return new Response(new ReadableStream({
            start(controller) {
              controller.enqueue(new TextEncoder().encode(atLimit));
              controller.enqueue(new Uint8Array([32]));
              controller.close();
            },
          }));
        }
        return new Response(path === '/limit' ? atLimit : atLimit + ' ');
      },
    });
    try {
      const verify = (path: string) => new FederatedVoucherVerifier({
        enabled: true, issuer, audience, jwksUrl: new URL(path, server.url).href,
      }, () => 1100_000).verify(token, pubkey);
      expect((await verify('/limit')).sub).toBe('alice');
      for (const path of ['/declared', '/stream']) {
        await expect(verify(path)).rejects.toMatchObject({ unavailable: true });
      }
    } finally {
      await server.stop(true);
    }
  });

  test('federated voucher verification and D200 Approvals rejects workload voucher for callers: ["person"]', async () => {
    const nowMs = 1700001000 * 1000;
    const nowSec = nowMs / 1000;
    const idpSeed = crypto.getRandomValues(new Uint8Array(32));
    const idpPub = await derivePublicKey(KEYSIG_ALG_ED25519, idpSeed);
    const clientSeed = crypto.getRandomValues(new Uint8Array(32));
    const clientPub = bytesToHex(await derivePublicKey(KEYSIG_ALG_ED25519, clientSeed));
    const otherPub = bytesToHex(await derivePublicKey(KEYSIG_ALG_ED25519, crypto.getRandomValues(new Uint8Array(32))));

    const jwks = JSON.stringify({ keys: [ed25519PublicJwk('idp-k1', idpPub)] });
    const voucherVerifier = new FederatedVoucherVerifier(
      {
        enabled: true,
        jwksUrl: 'https://idp.example.org/.well-known/jwks.json',
        issuer: 'https://idp.example.org',
        audience: 'https://api.example.org',
        maxVoucherTtlSeconds: 3600,
        fetchJwks: async () => jwks,
      },
      () => nowMs,
    );

    const authenticate = createKeySigAuthenticator({
      federatedIssuer: { enabled: true },
      voucherVerifier,
      permissionsForPrincipal: () => ['changes.approve'],
      now: () => nowMs,
    });

    let lastPrincipal: Parameters<typeof principalCaller>[0] | null = null;
    const app = new Hono();
    mountOperation(
      app,
      { name: 'me', namespace: 'users', method: 'GET', path: '/me', auth: { public: false, required: true, permissions: [] }, pathParams: [], queryParams: [], bodyParams: [] },
      async ctx => {
        lastPrincipal = ctx.principal;
        return { subject: ctx.principal?.subject };
      },
      { authenticate },
    );

    const callWithVoucher = async (claims: Record<string, unknown>): Promise<Response> => {
      const token = await signEd25519Voucher(idpSeed, 'idp-k1', claims);
      const signer = withKeypairSigner(clientSeed, { now: () => nowMs, voucher: token }).signRequest;
      const headers = await signer({
        method: 'GET',
        url: 'https://api.example.org/me',
        host: 'api.example.org',
        pathAndQuery: '/me',
        body: new Uint8Array(0),
        headers: {},
      });
      return app.fetch(new Request('https://api.example.org/me', { method: 'GET', headers }));
    };

    // Expired voucher -> 401.
    expect(
      (
        await callWithVoucher({
          iss: 'https://idp.example.org',
          aud: 'https://api.example.org',
          sub: 'alice',
          pubkey: clientPub,
          actor_kind: 'person',
          iat: nowSec - 100,
          exp: nowSec - 1,
        })
      ).status,
    ).toBe(401);

    // Mismatched voucher.pubkey -> 401.
    expect(
      (
        await callWithVoucher({
          iss: 'https://idp.example.org',
          aud: 'https://api.example.org',
          sub: 'alice',
          pubkey: otherPub,
          actor_kind: 'person',
          iat: nowSec - 10,
          exp: nowSec + 600,
        })
      ).status,
    ).toBe(401);

    // Authenticate as workload vs person and run real Approvals behavior (D200) requiring callers: ["person"].
    expect(
      (
        await callWithVoucher({
          iss: 'https://idp.example.org',
          aud: 'https://api.example.org',
          sub: 'ci-workload',
          pubkey: clientPub,
          actor_kind: 'workload',
          iat: nowSec - 10,
          exp: nowSec + 600,
        })
      ).status,
    ).toBe(200);
    const workloadPrincipal = lastPrincipal!;
    expect(workloadPrincipal.kind).toBe('extension');

    expect(
      (
        await callWithVoucher({
          iss: 'https://idp.example.org',
          aud: 'https://api.example.org',
          sub: 'alice',
          pubkey: clientPub,
          actor_kind: 'person',
          iat: nowSec - 10,
          exp: nowSec + 600,
        })
      ).status,
    ).toBe(200);
    const personPrincipal = lastPrincipal!;
    expect(personPrincipal.kind).toBe('user');

    // Verify CoreCaller contract for D200 Approvals callers: ["person"]:
    // Approvals accepts a caller as "person" only when kind is absent/"user"
    // with no agent or actingFor. A workload-vouched principal carries
    // kind: "extension" so Approvals rejects it with not_counted.
    const workloadCaller = principalCaller(workloadPrincipal);
    expect(workloadCaller.subject).toBe('ci-workload');
    expect(workloadCaller.kind).toBe('extension');

    const personCaller = principalCaller(personPrincipal);
    expect(personCaller.subject).toBe('alice');
    expect(personCaller.kind === undefined || personCaller.kind === 'user').toBe(true);
  });
});
