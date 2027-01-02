// S3 Signature Version 4 for signed requests and presigned URLs, also
// used by R2 in Workers. Both signatures use the same canonical encoding.
import { hex, hmacSha256, sha256Hex } from './sha256.js';

const encoder = new TextEncoder();

/** The keys an S3 request is signed with. */
export interface AwsCredentials {
  readonly accessKeyId: string;
  readonly secretAccessKey: string;
  readonly sessionToken?: string;
  /** When the keys stop working; absent for keys that do not. */
  readonly expires?: Date;
}

/** S3's URI encoding: every byte but A-Z, a-z, 0-9, -, ., _ and ~ as %XX, and / too unless keepSlash. */
export function s3Escape(value: string, keepSlash = false): string {
  let out = '';
  for (const byte of encoder.encode(value)) {
    const c = String.fromCharCode(byte);
    if (/[A-Za-z0-9\-._~]/u.test(c) || (keepSlash && c === '/')) out += c;
    else out += `%${byte.toString(16).toUpperCase().padStart(2, '0')}`;
  }
  return out;
}

/** A query as a V4 signature covers it: each name and value S3-escaped, in order. */
export function canonicalQuery(query: readonly (readonly [string, string])[]): string {
  return query
    .map(([name, value]) => `${s3Escape(name)}=${s3Escape(value)}`)
    .sort()
    .join('&');
}

/** The scope and signature of canonicalRequest made at stamp in region for s3. */
function signature(secret: string, region: string, stamp: string, canonicalRequest: string): { scope: string; signature: string } {
  const day = stamp.slice(0, 8);
  const scope = `${day}/${region}/s3/aws4_request`;
  const stringToSign = ['AWS4-HMAC-SHA256', stamp, scope, sha256Hex(canonicalRequest)].join('\n');
  let key: Uint8Array = encoder.encode(`AWS4${secret}`);
  for (const part of [day, region, 's3', 'aws4_request']) key = hmacSha256(key, encoder.encode(part));
  return { scope, signature: hex(hmacSha256(key, encoder.encode(stringToSign))) };
}

/** A signature's time, 20060102T150405Z. */
function stampOf(date: Date): string {
  return date.toISOString().replace(/[-:]/gu, '').replace(/\.\d{3}/u, '');
}

/** What signs a request or a URL. */
export interface Target {
  readonly method: string;
  /** The URL, whose path is S3-escaped. */
  readonly url: URL;
  readonly query: readonly (readonly [string, string])[];
}

/**
 * The headers of a V4-signed request (the Authorization header): it
 * signs host, x-amz-date, x-amz-content-sha256, x-amz-security-token, and
 * content-type and if-none-match when headers hold them.
 */
export function signV4(target: Target, headers: Record<string, string>, credentials: AwsCredentials, region: string, payloadHash: string, now: Date): Record<string, string> {
  const stamp = stampOf(now);
  const all: Record<string, string> = { ...headers, 'x-amz-date': stamp, 'x-amz-content-sha256': payloadHash };
  if (credentials.sessionToken) all['x-amz-security-token'] = credentials.sessionToken;
  const signedHeaders: [string, string][] = [['host', target.url.host]];
  for (const [name, value] of Object.entries(all)) {
    const lower = name.toLowerCase();
    if (lower.startsWith('x-amz-') || lower === 'content-type' || lower === 'if-none-match') signedHeaders.push([lower, value.trim()]);
  }
  signedHeaders.sort(([a], [b]) => (a < b ? -1 : a > b ? 1 : 0));
  const signed = signedHeaders.map(([name]) => name).join(';');
  const canonicalRequest = [
    target.method,
    target.url.pathname,
    canonicalQuery(target.query),
    signedHeaders.map(([name, value]) => `${name}:${value}\n`).join(''),
    signed,
    payloadHash,
  ].join('\n');
  const signing = signature(credentials.secretAccessKey, region, stamp, canonicalRequest);
  return {
    ...all,
    authorization: `AWS4-HMAC-SHA256 Credential=${credentials.accessKeyId}/${signing.scope}, SignedHeaders=${signed}, Signature=${signing.signature}`,
  };
}

/**
 * A V4 presigned URL for an already S3-escaped path, made at now
 * and living expiresInSeconds, with an unsigned payload: host, and
 * content-type when contentType is set, are its signed headers.
 */
export function presignV4(
  method: string,
  url: Pick<URL, 'protocol' | 'host' | 'pathname'>,
  credentials: AwsCredentials,
  region: string,
  contentType: string | undefined,
  expiresInSeconds: number,
  now: Date
): string {
  const stamp = stampOf(now);
  const headers: [string, string][] = [['host', url.host]];
  if (contentType !== undefined) headers.unshift(['content-type', contentType.trim()]);
  const signed = headers.map(([name]) => name).join(';');
  const query: [string, string][] = [
    ['X-Amz-Algorithm', 'AWS4-HMAC-SHA256'],
    ['X-Amz-Credential', `${credentials.accessKeyId}/${stamp.slice(0, 8)}/${region}/s3/aws4_request`],
    ['X-Amz-Date', stamp],
    ['X-Amz-Expires', String(expiresInSeconds)],
    ['X-Amz-SignedHeaders', signed],
  ];
  if (credentials.sessionToken) query.push(['X-Amz-Security-Token', credentials.sessionToken]);
  const canonical = canonicalQuery(query);
  const canonicalRequest = [method, url.pathname, canonical, headers.map(([name, value]) => `${name}:${value}\n`).join(''), signed, 'UNSIGNED-PAYLOAD'].join(
    '\n'
  );
  const signing = signature(credentials.secretAccessKey, region, stamp, canonicalRequest);
  return `${url.protocol}//${url.host}${url.pathname}?${canonical}&X-Amz-Signature=${signing.signature}`;
}
