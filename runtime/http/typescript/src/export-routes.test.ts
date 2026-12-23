import { AsyncLocalStorage } from 'node:async_hooks';
import { describe, expect, test } from 'bun:test';
import { exportStream, notFound, problemResponse, HttpProblem, type Page, type PageRequest, type PageSpec, type RequestContext } from './index';

/*
The stream of a generated router's exports (#820), over a list of the
test's own. The generated router runs it over the real repositories in
tsrestgen's batch_op_runtime.test.ts.
*/

const spec = { defaultLimit: 2, maxLimit: 3 } as PageSpec;
const context = (query = '', signal = new AbortController().signal): RequestContext => ({ requestId: 'r1', query: new URLSearchParams(query), signal }) as unknown as RequestContext;
const refusal = async (error: unknown): Promise<Response> => problemResponse(error instanceof HttpProblem ? error : new HttpProblem(500, 'An unexpected error occurred', { code: 'internal_error' }), 'r1');

/** A list of pages, which records what it is asked for; a page that is an error is thrown. */
function list(...pages: (unknown[] | Error)[]) {
  const asked: PageRequest[] = [];
  const read = async (page: PageRequest): Promise<Page<unknown>> => {
    asked.push(page);
    const at = page.cursor === undefined ? 0 : Number(page.cursor);
    const items = pages[at]!;
    if (items instanceof Error) throw items;
    return { items, next: at + 1 < pages.length ? String(at + 1) : null };
  };
  return { asked, read };
}
const lines = (text: string): unknown[] => text.trimEnd().split('\n').map(line => JSON.parse(line));

describe('exportStream', () => {
  test('streams every page as lines, and ends with how many rows there were', async () => {
    const { asked, read } = list([{ n: 1 }, { n: 2 }], [], [{ n: 3 }]);
    const response = await exportStream(context('limit=1&cursor=9'), spec, read, refusal);
    expect(response.headers.get('content-type')).toBe('application/x-ndjson');
    expect(lines(await response.text())).toEqual([{ n: 1 }, { n: 2 }, { n: 3 }, { $end: { rows: 3 } }]);
    // The request's own page is not the export's.
    expect(asked.map(page => [page.cursor, page.limit])).toEqual([
      [undefined, 3],
      ['1', 3],
      ['2', 3],
    ]);
  });

  test('a failure before the first byte is thrown, and one after it is the last line', async () => {
    await expect(exportStream(context(), spec, list(notFound('gone')).read, refusal)).rejects.toThrow('gone');
    const { read } = list([{ n: 1 }], new Error('the database went away'));
    const sent = lines(await (await exportStream(context(), spec, read, refusal)).text());
    expect(sent).toEqual([{ n: 1 }, { $error: { type: 'about:blank', title: 'Internal Server Error', status: 500, detail: 'An unexpected error occurred', code: 'internal_error', requestId: 'r1' } }]);
  });

  test('reads a page when the client takes the one before, and none once it is gone', async () => {
    const { asked, read } = list([1], [2], [3], [4]);
    const reader = (await exportStream(context(), spec, read, refusal)).body!.getReader();
    await reader.read();
    await Bun.sleep(5);
    expect(asked.length).toBe(1);
    await reader.read();
    expect(asked.length).toBe(2);
    await reader.cancel();
    await Bun.sleep(5);
    expect(asked.length).toBe(2);
  });

  test('a read the leaving client ended fails the stream, with no line for no one', async () => {
    const gone = new AbortController();
    const read = async (page: PageRequest): Promise<Page<unknown>> => {
      if (page.cursor === undefined) return { items: [1], next: '1' };
      gone.abort();
      throw new Error('cancelled');
    };
    const reader = (await exportStream(context('', gone.signal), spec, read, refusal)).body!.getReader();
    await reader.read();
    await expect(reader.read()).rejects.toThrow('cancelled');
  });

  test("a page read after the route returned is within the request's context", async () => {
    const caller = new AsyncLocalStorage<string>();
    const seen: (string | undefined)[] = [];
    const { read } = list([1], [2]);
    const response = await caller.run('ada', () =>
      exportStream(
        context(),
        spec,
        page => {
          seen.push(caller.getStore());
          return read(page);
        },
        refusal
      )
    );
    await response.text();
    expect(seen).toEqual(['ada', 'ada']);
  });
});
