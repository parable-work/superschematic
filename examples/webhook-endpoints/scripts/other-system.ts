// The other system: it registers a URL of its own for an event of issues-api,
// and acts on what it is sent. It has nothing of superschematic's. A receiver
// in any language does these three things, in this order: check the signature
// over the body as it came, skip an event it has seen, answer 2xx soon.
//
//   ISSUES_API_KEY=... bun scripts/other-system.ts [event]
import { createHmac, timingSafeEqual } from 'node:crypto';

/** The body of a delivery. */
export interface Told {
  readonly eventId: string;
  readonly name: string;
  readonly timestamp: string;
  readonly data: Readonly<Record<string, unknown>>;
}

/** How old a delivery may be, in seconds, so that a copy of one is of no use later. */
const TOLERANCE_SECONDS = 300;

/** Whether the request was signed with secret, just now. While a secret is changed over, the header holds two signatures. */
export function signedWith(secret: string, headers: Headers, body: string): boolean {
  const id = headers.get('webhook-id');
  const at = headers.get('webhook-timestamp');
  if (!id || !at || !(Math.abs(Date.now() / 1000 - Number(at)) <= TOLERANCE_SECONDS)) return false;
  const key = Buffer.from(secret.replace(/^whsec_/, ''), 'base64');
  const expected = createHmac('sha256', key).update(`${id}.${at}.${body}`).digest();
  return (headers.get('webhook-signature') ?? '').split(' ').some(signature => {
    const [version, value = ''] = signature.split(',');
    const given = Buffer.from(value, 'base64');
    return version === 'v1' && given.length === expected.length && timingSafeEqual(given, expected);
  });
}

/**
 * Listens for deliveries and hands act each event once. secret answers the one
 * the endpoint has now. A real system keeps the ids it has seen, with what it
 * did, in its database.
 */
export function listen(port: number, secret: () => string, act: (told: Told, headers: Headers) => void) {
  const seen = new Set<string>();
  return Bun.serve({
    hostname: '127.0.0.1',
    port,
    async fetch(request) {
      const body = await request.text();
      if (!signedWith(secret(), request.headers, body)) return new Response(null, { status: 401 });
      const told = JSON.parse(body) as Told;
      if (!seen.has(told.eventId)) {
        act(told, request.headers);
        seen.add(told.eventId);
      }
      return new Response(null, { status: 204 });
    }
  });
}

if (import.meta.main) {
  const api = process.env.ISSUES_API ?? 'http://127.0.0.1:8080';
  const apiKey = process.env.ISSUES_API_KEY;
  if (!apiKey) throw new Error('set ISSUES_API_KEY to an API key that holds issues.read and webhooks.use, as the README says');

  let secret = '';
  const server = listen(
    4392,
    () => secret,
    told => console.log(`${told.timestamp} ${told.name} ${JSON.stringify(told.data)}`)
  );
  const answer = await fetch(`${api}/api/webhook-endpoints`, {
    method: 'POST',
    headers: { authorization: `Bearer ${apiKey}`, 'content-type': 'application/json' },
    body: JSON.stringify({ event: process.argv[2] ?? 'issue.opened', url: `http://127.0.0.1:${server.port}/issues`, description: 'scripts/other-system.ts' })
  });
  if (!answer.ok) throw new Error(`issues-api refused the endpoint: ${await answer.text()}`);
  const { data } = (await answer.json()) as { data: { endpoint: { id: string }; secret: string } };
  // The secret is in this answer and no other. A real system keeps it with its
  // own secrets; this one makes a new endpoint each time it starts.
  secret = data.secret;
  console.log(`endpoint ${data.endpoint.id} is told of each event. Stop with Ctrl-C.`);
}
