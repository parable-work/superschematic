// Google's side of a sign-in, played: its discovery document, its key and
// its token endpoint, which signs an ID token for whoever is to sign in.
import type { OidcSignInRoutesOptions } from '@superschematic/http-runtime/oidc';

const ISSUER = 'https://accounts.google.com';
const TOKENS = 'https://oauth2.googleapis.com/token';
const KEYS = 'https://www.googleapis.com/oauth2/v3/certs';

const base64url = (data: string | ArrayBuffer) => Buffer.from(data as string).toString('base64url');

export interface Account {
  readonly email: string;
  readonly name: string;
  /** The Workspace domain, which an account of no Workspace has none of. */
  readonly hd?: string;
}

export async function playGoogle(clientId: string) {
  const algorithm = { name: 'RSASSA-PKCS1-v1_5', hash: 'SHA-256' };
  const pair = await crypto.subtle.generateKey({ ...algorithm, modulusLength: 2048, publicExponent: new Uint8Array([1, 0, 1]) }, true, ['sign', 'verify']);
  const { kty, n, e } = await crypto.subtle.exportKey('jwk', pair.publicKey);
  /** The accounts that agreed to sign in, by the code Google gave each. */
  const codes = new Map<string, { account: Account; nonce: string }>();

  const network: Pick<OidcSignInRoutesOptions, 'fetch' | 'fetchKeys'> = {
    fetchKeys: async url =>
      url === KEYS
        ? { keys: [{ kty, n, e, kid: 'key-1', alg: 'RS256', use: 'sig' }] }
        : { issuer: ISSUER, authorization_endpoint: `${ISSUER}/o/oauth2/v2/auth`, token_endpoint: TOKENS, jwks_uri: KEYS },
    fetch: (async (_url: string, init: RequestInit) => {
      const { account, nonce } = codes.get(new URLSearchParams(String(init.body)).get('code')!)!;
      const at = Math.floor(Date.now() / 1000);
      const claims = { iss: ISSUER, aud: clientId, azp: clientId, sub: `sub-${account.email}`, iat: at, exp: at + 3600, nonce, email_verified: true, ...account };
      const signed = `${base64url(JSON.stringify({ alg: 'RS256', kid: 'key-1', typ: 'JWT' }))}.${base64url(JSON.stringify(claims))}`;
      const signature = await crypto.subtle.sign(algorithm, pair.privateKey, new TextEncoder().encode(signed));
      return Response.json({ access_token: 'unused', id_token: `${signed}.${base64url(signature)}` });
    }) as typeof fetch
  };

  return {
    network,
    /** The query Google sends the browser back with, once account agrees at the address login redirected to. */
    agree(address: string, account: Account): string {
      const asked = new URL(address).searchParams;
      const code = crypto.randomUUID();
      codes.set(code, { account, nonce: asked.get('nonce')! });
      return new URLSearchParams({ code, state: asked.get('state')! }).toString();
    }
  };
}
