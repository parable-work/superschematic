import { AsyncLocalStorage } from 'node:async_hooks';
import type { RequestContext } from './operation.js';
import { readPage, type Page, type PageRequest, type PageSpec } from './page.js';

/*
The handler of a generated router's exports (#820): the route the loader
adds beside a list that declares export, which streams every row the list
holds for its caller, one JSON value a line (application/x-ndjson).

It reads the list a page at a time, by the list's own handler, so an
export holds what the list holds: its filter, its search and its order,
its row rule, its table's @audience and its tenant. A page is read when
the client has taken the one before, and none is kept, so a slow client
holds neither the rows nor a transaction. Each page is a transaction of its
own, after the last row of the one before: an export is no snapshot, and a
row written behind the cursor while it runs is not in it.

An export may outlast what let its caller begin it, so the route
establishes the caller anew before each page after the first, as a
subscription's does before each run (exportOperation in hono.ts). One who
may no longer read gets no more rows, and the refusal as the last line.

A page that fails before the first byte is answered as the list answers
it. After it the status is sent, so the stream says how it ended in its
last line, which no row can be, since no view has a member whose name
begins with $:

    {"$end":{"rows":1204}}      every row was sent
    {"$error":{"status":500,…}} the rows stop short, for this problem

A stream that ends with neither was cut.
*/

/** The media type of an export. */
export const EXPORT_CONTENT_TYPE = 'application/x-ndjson';

const encoder = new TextEncoder();

/** One page's rows as lines. */
function lines(rows: readonly unknown[]): string {
  return rows.map(row => `${JSON.stringify(row)}\n`).join('');
}

/** A request's query without the page it asks for: an export has none. */
function unpaged(query: URLSearchParams): URLSearchParams {
  const out = new URLSearchParams(query);
  out.delete('cursor');
  out.delete('limit');
  return out;
}

/**
 * Streams every row of a list (#820): read answers the page it is asked
 * for, by the list's own handler, and spec is the list's, whose maxLimit
 * is how many rows a page of the export reads; refusal is the problem
 * response the route answers a failure with. The response's status waits
 * for the first page, so its refusal is the list's.
 */
export async function exportStream(
  ctx: RequestContext,
  spec: PageSpec,
  read: (page: PageRequest) => Promise<Page<unknown>>,
  refusal: (error: unknown) => Promise<Response>
): Promise<Response> {
  const asked: PageRequest = { ...readPage(unpaged(ctx.query), spec), limit: spec.maxLimit };
  const first = await read(asked);
  async function* chunks(): AsyncGenerator<string, void> {
    let page = first;
    for (let rows = 0; ; ) {
      rows += page.items.length;
      if (page.next === null) {
        yield `${lines(page.items)}${JSON.stringify({ $end: { rows } })}\n`;
        return;
      }
      // A page may hold no row and still name the next.
      if (page.items.length > 0) yield lines(page.items);
      try {
        page = await read({ ...asked, cursor: page.next });
      } catch (error) {
        // The client is gone: there is no one to tell.
        if (ctx.signal.aborted) throw error;
        const refused = await refusal(error);
        yield `${JSON.stringify({ $error: await refused.json() })}\n`;
        return;
      }
    }
  }
  const sent = chunks();
  // The stream's reads run after the route has returned: within the
  // request's caller and tenant still.
  const within = AsyncLocalStorage.snapshot();
  const body = new ReadableStream<Uint8Array>(
    {
      async pull(controller) {
        const chunk = await within(() => sent.next());
        if (chunk.done) controller.close();
        else controller.enqueue(encoder.encode(chunk.value));
      },
      async cancel() {
        await sent.return();
      },
    },
    // Nothing is read ahead of the client.
    { highWaterMark: 0 }
  );
  return new Response(body, {
    status: 200,
    headers: {
      'content-type': EXPORT_CONTENT_TYPE,
      'cache-control': 'no-store',
      'x-content-type-options': 'nosniff',
      'x-request-id': ctx.requestId,
    },
  });
}
