import type { BucketBody, BucketObject } from './bucket.js';

/*
What the buckets on S3 (./bucket-s3) and on Azure Blob Storage
(./bucket-azure) share (#1088): reading a body whole, the names they take,
the object a response's headers describe, a failure's message, and the few
elements of the XML their services answer that they read.
*/

/** The fetch a provider's bucket calls. */
export type FetchLike = (input: string, init?: RequestInit) => Promise<Response>;

/** The environment a provider's bucket reads its credentials from. */
export type StackEnvLike = Readonly<Record<string, string | undefined>>;

/** A control character: Unicode's Cc. */
export const CONTROL = /[\u0000-\u001f\u007f-\u009f]/u;

/** A body's bytes, whole. */
export async function bodyBytes(body: BucketBody): Promise<Uint8Array> {
  if (typeof body === 'string') return new TextEncoder().encode(body);
  if (body instanceof Uint8Array) return body;
  return new Uint8Array(await new Response(body).arrayBuffer());
}

/** Throws for a name that is no key a provider takes as slash-separated segments: one with an empty, . or .. segment, or a leading or trailing slash. */
export function checkSegments(name: string, provider: string): void {
  if (name.split('/').some(segment => segment === '' || segment === '.' || segment === '..')) {
    throw new Error(`object name ${JSON.stringify(name)} is no key a bucket on ${provider} takes: want slash-separated segments with no empty, . or .. segment`);
  }
}

/** What a HEAD's or a GET's headers say of the object name. */
export function httpObject(name: string, headers: Headers): BucketObject {
  const contentType = headers.get('content-type');
  const modified = headers.get('last-modified');
  return {
    name,
    size: Number(headers.get('content-length') ?? 0),
    ...(contentType ? { contentType } : {}),
    ...(modified ? { updated: new Date(modified) } : {}),
  };
}

const ENTITIES: Readonly<Record<string, string>> = { amp: '&', lt: '<', gt: '>', quot: '"', apos: "'" };

/** XML text with its entities and character references read. */
function unescapeXml(text: string): string {
  return text.replace(/&(#x[0-9a-fA-F]+|#[0-9]+|[a-z]+);/gu, (whole, ref: string) => {
    if (ref.startsWith('#x')) return String.fromCodePoint(Number.parseInt(ref.slice(2), 16));
    if (ref.startsWith('#')) return String.fromCodePoint(Number.parseInt(ref.slice(1), 10));
    return ENTITIES[ref] ?? whole;
  });
}

/** The text of the first element named tag in xml, undefined when there is none. */
export function xmlText(xml: string, tag: string): string | undefined {
  const match = new RegExp(`<${tag}(?:\\s[^>]*)?>([\\s\\S]*?)</${tag}>`, 'u').exec(xml);
  return match ? unescapeXml(match[1]!) : undefined;
}

/** The inner XML of every element named tag in xml, in order. */
export function xmlEntries(xml: string, tag: string): string[] {
  return [...xml.matchAll(new RegExp(`<${tag}(?:\\s[^>]*)?>([\\s\\S]*?)</${tag}>`, 'gu'))].map(match => match[1]!);
}

/** The error a failed answer says: its status, and the service's code and message, which it reads from the body. */
export async function failure(bucket: string, operation: string, response: Response): Promise<Error> {
  const body = await response.text().catch(() => '');
  const code = xmlText(body, 'Code') ?? response.headers.get('x-ms-error-code') ?? undefined;
  const message = xmlText(body, 'Message')?.split('\n')[0]?.trim();
  const detail = code ? `: ${code}${message ? `: ${message}` : ''}` : '';
  return new Error(`bucket ${bucket}: ${operation}: ${response.status} ${response.statusText}${detail}`);
}
